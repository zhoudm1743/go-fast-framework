package rabbitmq_driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/rabbitmq/amqp091-go"
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

const (
	defaultQueueName = "default"
	defaultPrefix    = "gofast"
	defaultWorkers   = 1
)

// Config RabbitMQ 队列驱动配置。
//
// 队列映射：OnQueue("emails") → RabbitMQ 持久化队列 <Prefix>.emails（默认前缀 gofast，
// 省略 OnQueue 时为 gofast.default）。通过默认交换机 "" 按队列名直连路由。
type Config struct {
	URL             string        // 必填，如 amqp://rabbitmq:rabbitmq@192.168.110.213:5672/
	Prefix          string        // 队列名前缀，默认 gofast
	Queues          []string      // 消费的队列名列表，默认 ["default"]
	Workers         int           // 每个队列的消费协程数，默认 1
	Prefetch        int           // 每个消费者 channel 的 QoS 预取数，默认 Workers*2
	DialTimeout     time.Duration // 连接超时，默认 5s
	ShutdownTimeout time.Duration // 优雅停机等待在途任务完成的最长时间，默认 10s
}

type amqpConn interface {
	Channel() (amqpChannel, error)
	Close() error
	CloseDeadline(deadline time.Time) error
}

type amqpChannel interface {
	Qos(prefetchCount, prefetchSize int, global bool) error
	QueueDeclare(name string, durable, autoDelete, exclusive, noWait bool, args amqp091.Table) (amqp091.Queue, error)
	ConsumeWithContext(ctx context.Context, queue, consumer string, autoAck, exclusive, noLocal, noWait bool, args amqp091.Table) (<-chan amqp091.Delivery, error)
	PublishWithContext(ctx context.Context, exchange, key string, mandatory, immediate bool, msg amqp091.Publishing) error
	Close() error
}

type realConn struct {
	c *amqp091.Connection
}

func (r *realConn) Channel() (amqpChannel, error)   { return r.c.Channel() }
func (r *realConn) Close() error                    { return r.c.Close() }
func (r *realConn) CloseDeadline(t time.Time) error { return r.c.CloseDeadline(t) }

type dialFunc func(ctx context.Context, url string, timeout time.Duration) (amqpConn, error)

// RabbitMQDriver 基于 RabbitMQ 的队列驱动（实现 contracts.Queue）。
//
// 延迟任务（Delay）与失败重试退避由进程内调度器到期后重新发布；
// 若进程在到期前退出，尚未发布的延迟/重试任务不会保留。
type RabbitMQDriver struct {
	log       contracts.Log
	cfg       Config
	conn      amqpConn
	pubCh     amqpChannel
	pubMu     sync.Mutex
	declareMu sync.Mutex
	declared  sync.Map
	consumers []amqpChannel

	ctx            context.Context
	cancel         context.CancelFunc
	consumeCtx     context.Context
	cancelConsume  context.CancelFunc
	wg             sync.WaitGroup
	consumeWg      sync.WaitGroup
	scheduler      *driverkit.Scheduler
	ps             *driverkit.PubSubRunner
	psMu           sync.Mutex
	psCtx          context.Context
	psCancel       context.CancelFunc
	psSched        *driverkit.RawScheduler
	startedTopics  sync.Map
	pubSubChMu     sync.Mutex
	pubSubChannels []amqpChannel

	mu      sync.Mutex
	stopped bool
}

// New 创建 RabbitMQ 队列驱动：建立连接、声明持久化队列并启动消费者。
func New(log contracts.Log, cfg Config) (*RabbitMQDriver, error) {
	return newWithDeps(log, cfg, defaultDial)
}

func defaultDial(_ context.Context, url string, timeout time.Duration) (amqpConn, error) {
	conn, err := amqp091.DialConfig(url, amqp091.Config{
		Heartbeat: 10 * time.Second,
		Dial: func(network, addr string) (net.Conn, error) {
			d := net.Dialer{Timeout: timeout}
			return d.Dial(network, addr)
		},
	})
	if err != nil {
		return nil, err
	}
	return &realConn{c: conn}, nil
}

func newWithDeps(log contracts.Log, cfg Config, dial dialFunc) (*RabbitMQDriver, error) {
	if log == nil {
		return nil, errors.New("[GoFast] rabbitmq queue: log 不能为 nil")
	}
	if cfg.URL == "" {
		return nil, errors.New("[GoFast] rabbitmq queue: URL 不能为空")
	}
	if cfg.Prefix == "" {
		cfg.Prefix = defaultPrefix
	}
	if len(cfg.Queues) == 0 {
		cfg.Queues = []string{defaultQueueName}
	}
	if cfg.Workers <= 0 {
		cfg.Workers = defaultWorkers
	}
	if cfg.Prefetch <= 0 {
		cfg.Prefetch = cfg.Workers * 2
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 5 * time.Second
	}
	if cfg.ShutdownTimeout <= 0 {
		cfg.ShutdownTimeout = 10 * time.Second
	}

	dialCtx, cancelDial := context.WithTimeout(context.Background(), cfg.DialTimeout)
	conn, err := dial(dialCtx, cfg.URL, cfg.DialTimeout)
	cancelDial()
	if err != nil {
		return nil, fmt.Errorf("[GoFast] rabbitmq queue connect: %w", err)
	}

	pubCh, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("[GoFast] rabbitmq queue open publish channel: %w", err)
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	consumeCtx, cancelConsume := context.WithCancel(context.Background())
	r := &RabbitMQDriver{
		log:           log,
		cfg:           cfg,
		conn:          conn,
		pubCh:         pubCh,
		ctx:           runCtx,
		cancel:        runCancel,
		consumeCtx:    consumeCtx,
		cancelConsume: cancelConsume,
	}
	r.scheduler = driverkit.NewScheduler(runCtx, r.publish, func(p driverkit.Payload, err error) {
		r.log.WithError(err).WithField("job", p.Signatures).
			Error("[GoFast] rabbitmq queue 延迟任务发布失败")
	})

	cleanupOnErr := func(e error) (*RabbitMQDriver, error) {
		cancelConsume()
		runCancel()
		_ = conn.CloseDeadline(time.Now().Add(2 * time.Second))
		return nil, e
	}

	seen := make(map[string]struct{}, len(cfg.Queues))
	for _, q := range cfg.Queues {
		if q == "" {
			q = defaultQueueName
		}
		if _, ok := seen[q]; ok {
			continue
		}
		seen[q] = struct{}{}

		ch, err := conn.Channel()
		if err != nil {
			return cleanupOnErr(fmt.Errorf("[GoFast] rabbitmq queue open consumer channel: %w", err))
		}
		if err := ch.Qos(cfg.Prefetch, 0, false); err != nil {
			_ = ch.Close()
			return cleanupOnErr(fmt.Errorf("[GoFast] rabbitmq queue qos: %w", err))
		}
		qname := r.queueName(q)
		if _, err := ch.QueueDeclare(qname, true, false, false, false, nil); err != nil {
			_ = ch.Close()
			return cleanupOnErr(fmt.Errorf("[GoFast] rabbitmq queue declare %q: %w", qname, err))
		}
		r.declared.Store(qname, struct{}{})
		deliveries, err := ch.ConsumeWithContext(consumeCtx, qname, "", false, false, false, false, nil)
		if err != nil {
			_ = ch.Close()
			return cleanupOnErr(fmt.Errorf("[GoFast] rabbitmq queue consume %q: %w", qname, err))
		}
		r.consumers = append(r.consumers, ch)
		for i := 0; i < cfg.Workers; i++ {
			r.wg.Add(1)
			r.consumeWg.Add(1)
			go r.consume(deliveries)
		}
	}

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.scheduler.Run()
	}()
	r.initPubSub()
	return r, nil
}

func (r *RabbitMQDriver) queueName(queue string) string {
	if queue == "" {
		queue = defaultQueueName
	}
	return r.cfg.Prefix + "." + queue
}

func (r *RabbitMQDriver) consume(deliveries <-chan amqp091.Delivery) {
	defer r.wg.Done()
	defer r.consumeWg.Done()
	for {
		select {
		case <-r.ctx.Done():
			return
		case d, ok := <-deliveries:
			if !ok {
				return
			}
			r.handleDelivery(d)
		}
	}
}

func (r *RabbitMQDriver) handleDelivery(d amqp091.Delivery) {
	var payload driverkit.Payload
	if err := json.Unmarshal(d.Body, &payload); err != nil {
		r.log.Errorf("[GoFast] rabbitmq queue 反序列化失败: %v", err)
		_ = d.Nack(false, false)
		return
	}

	err := r.runPayload(payload)
	if err == nil {
		_ = d.Ack(false)
		return
	}

	if payload.Attempts <= payload.Retry {
		payload.Attempts++
		backoff := time.Duration(payload.Attempts-1) * 500 * time.Millisecond
		r.log.WithError(err).
			WithField("job", payload.Signatures).
			WithField("attempt", payload.Attempts).
			Warn("[GoFast] rabbitmq queue 任务失败，即将重试")
		r.scheduler.Schedule(payload, time.Now().Add(backoff))
		_ = d.Ack(false)
		return
	}

	r.log.WithError(err).WithField("job", payload.Signatures).
		Errorf("[GoFast] rabbitmq queue 任务重试 %d 次后仍失败，已丢弃", payload.Retry)
	_ = d.Nack(false, false)
}

func (r *RabbitMQDriver) runPayload(payload driverkit.Payload) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("[GoFast] rabbitmq queue job %v panic: %v", payload.Signatures, rec)
		}
	}()
	for _, rawJob := range payload.Jobs {
		rj, err := driverkit.ResolveJob(rawJob)
		if err != nil {
			return err
		}
		if err := rj.Handle("rabbitmq"); err != nil {
			return err
		}
	}
	return nil
}

func (r *RabbitMQDriver) enqueue(p *driverkit.Pending) error {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return errors.New("[GoFast] rabbitmq queue: 队列已关闭，无法派发新任务")
	}
	r.mu.Unlock()

	sigs, rawJobs, err := driverkit.MarshalJobs(p.GetJobs())
	if err != nil {
		return fmt.Errorf("[GoFast] rabbitmq queue marshal: %w", err)
	}
	payload := driverkit.Payload{
		Signatures: sigs,
		Jobs:       rawJobs,
		Queue:      p.GetQueue(),
		Retry:      p.GetRetry(),
		Attempts:   1,
		CreatedAt:  time.Now().Unix(),
	}

	if d := p.GetDelay(); !d.IsZero() && time.Until(d) > 0 {
		r.scheduler.Schedule(payload, d)
		return nil
	}
	return r.publish(r.ctx, payload)
}

func (r *RabbitMQDriver) publish(ctx context.Context, payload driverkit.Payload) error {
	if ctx.Err() != nil {
		return errors.New("[GoFast] rabbitmq queue: 队列已关闭，无法派发新任务")
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("[GoFast] rabbitmq queue marshal payload: %w", err)
	}

	qname := r.queueName(payload.Queue)
	if err := r.ensureQueue(qname); err != nil {
		return err
	}

	r.pubMu.Lock()
	defer r.pubMu.Unlock()
	if err := r.pubCh.PublishWithContext(ctx, "", qname, false, false, amqp091.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp091.Persistent,
		Body:         data,
		Timestamp:    time.Now(),
	}); err != nil {
		if ctx.Err() != nil {
			return errors.New("[GoFast] rabbitmq queue: 队列已关闭，无法派发新任务")
		}
		return fmt.Errorf("[GoFast] rabbitmq queue publish: %w", err)
	}
	return nil
}

// ensureQueue 确保目标队列已在 broker 声明为持久化队列。
// RabbitMQ 默认交换机会静默丢弃路由到不存在队列的消息，因此按需声明后再发布。
func (r *RabbitMQDriver) ensureQueue(qname string) error {
	if _, ok := r.declared.Load(qname); ok {
		return nil
	}
	r.declareMu.Lock()
	defer r.declareMu.Unlock()
	if _, ok := r.declared.Load(qname); ok {
		return nil
	}

	r.pubMu.Lock()
	_, err := r.pubCh.QueueDeclare(qname, true, false, false, false, nil)
	r.pubMu.Unlock()
	if err != nil {
		return fmt.Errorf("[GoFast] rabbitmq queue declare %q: %w", qname, err)
	}
	r.declared.Store(qname, struct{}{})
	return nil
}

// Stop 优雅关闭：
//  1. 拒绝新的投递；
//  2. 取消消费（basic.cancel），停止拉取新消息，同时让 worker 把已拉取/预取的在途任务执行完并 Ack；
//  3. 等待在途任务完成（上限 ShutdownTimeout，默认 10s）；
//  4. 停止延迟调度器并关闭底层连接。
func (r *RabbitMQDriver) Stop() {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return
	}
	r.stopped = true
	r.mu.Unlock()

	if r.ps != nil {
		_ = r.ps.Close(context.Background())
	}
	r.cancelConsume()
	drained := make(chan struct{})
	go func() {
		r.consumeWg.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(r.cfg.ShutdownTimeout):
	}

	r.cancel()
	_ = r.conn.CloseDeadline(time.Now().Add(2 * time.Second))
	r.pubSubChMu.Lock()
	r.pubSubChannels = nil
	r.pubSubChMu.Unlock()
	r.wg.Wait()
}
