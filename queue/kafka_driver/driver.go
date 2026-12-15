package kafka_driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/segmentio/kafka-go"
	"github.com/segmentio/kafka-go/sasl/plain"
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

const (
	defaultQueueName = "default"
	defaultTopic     = "gofast-queue"
	defaultGroupID   = "gofast-queue"
	defaultWorkers   = 1
)

// Config Kafka 队列驱动配置。
//
// 队列与 Topic 映射：default 队列写入 Topic（默认 gofast-queue），
// 其他队列名写入 <Topic>-<queue>（如 OnQueue("emails") → gofast-queue-emails）。
// 消费者仅订阅 Queues 中声明的队列（默认 ["default"]）。
type Config struct {
	Brokers     []string      // 必填，broker 地址列表，如 []string{"192.168.110.223:9092"}
	Topic       string        // 基础主题名，默认 gofast-queue
	Queues      []string      // 消费的队列名列表，默认 ["default"]
	GroupID     string        // 消费者组 ID，默认 gofast-queue
	Workers     int           // 每个队列的消费协程数，默认 1
	Username    string        // 可选 SASL PLAIN 用户名
	Password    string        // 可选 SASL PLAIN 密码
	DialTimeout time.Duration // 连接超时，默认 5s
}

type kafkaWriter interface {
	WriteMessages(ctx context.Context, msgs ...kafka.Message) error
	Close() error
}

type kafkaReader interface {
	FetchMessage(ctx context.Context) (kafka.Message, error)
	CommitMessages(ctx context.Context, msgs ...kafka.Message) error
	Close() error
}

type driverDeps struct {
	checkConn func(ctx context.Context) error
	newWriter func() kafkaWriter
	newReader func(topic string) kafkaReader
}

// KafkaDriver 基于 Kafka 的队列驱动（实现 contracts.Queue）。
//
// 延迟任务（Delay）与失败重试退避由进程内调度器到期后写回 Kafka；
// 若进程在到期前退出，尚未写回 Kafka 的延迟/重试任务不会保留。
type KafkaDriver struct {
	log     contracts.Log
	cfg     Config
	writer  kafkaWriter
	readers []kafkaReader

	ctx           context.Context
	cancel        context.CancelFunc
	wg            sync.WaitGroup
	scheduler     *driverkit.Scheduler
	deps          driverDeps
	ps            *driverkit.PubSubRunner
	psMu          sync.Mutex
	psCtx         context.Context
	psCancel      context.CancelFunc
	psSched       *driverkit.RawScheduler
	startedTopics sync.Map

	mu      sync.Mutex
	stopped bool
}

// New 创建 Kafka 队列驱动：校验配置并探测 broker 连通性，随后启动消费协程。
func New(log contracts.Log, cfg Config) (*KafkaDriver, error) {
	return newWithDeps(log, cfg, driverDeps{})
}

func newWithDeps(log contracts.Log, cfg Config, deps driverDeps) (*KafkaDriver, error) {
	if log == nil {
		return nil, errors.New("[GoFast] kafka queue: log 不能为 nil")
	}
	if len(cfg.Brokers) == 0 {
		return nil, errors.New("[GoFast] kafka queue: brokers 不能为空")
	}
	if cfg.Topic == "" {
		cfg.Topic = defaultTopic
	}
	if cfg.GroupID == "" {
		cfg.GroupID = defaultGroupID
	}
	if len(cfg.Queues) == 0 {
		cfg.Queues = []string{defaultQueueName}
	}
	if cfg.Workers <= 0 {
		cfg.Workers = defaultWorkers
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 5 * time.Second
	}

	if deps.checkConn == nil {
		dialer := buildDialer(cfg)
		deps.checkConn = func(ctx context.Context) error {
			conn, err := dialer.DialContext(ctx, "tcp", cfg.Brokers[0])
			if err != nil {
				return err
			}
			defer conn.Close()
			_, err = conn.Brokers()
			return err
		}
		deps.newWriter = func() kafkaWriter {
			w := kafka.NewWriter(kafka.WriterConfig{
				Brokers:      cfg.Brokers,
				Dialer:       dialer,
				Balancer:     &kafka.LeastBytes{},
				RequiredAcks: int(kafka.RequireAll),
			})
			w.AllowAutoTopicCreation = true
			return w
		}
		deps.newReader = func(topic string) kafkaReader {
			return kafka.NewReader(kafka.ReaderConfig{
				Brokers:     cfg.Brokers,
				GroupID:     cfg.GroupID,
				GroupTopics: []string{topic},
				Dialer:      dialer,
				MinBytes:    1,
				MaxBytes:    10 << 20,
				MaxWait:     time.Second,
			})
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.DialTimeout)
	err := deps.checkConn(ctx)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("[GoFast] kafka queue connect: %w", err)
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	k := &KafkaDriver{
		log:    log,
		cfg:    cfg,
		writer: deps.newWriter(),
		ctx:    runCtx,
		cancel: runCancel,
		deps:   deps,
	}
	k.initPubSub()
	k.scheduler = driverkit.NewScheduler(runCtx, k.publish, func(p driverkit.Payload, err error) {
		k.log.WithError(err).WithField("job", p.Signatures).
			Error("[GoFast] kafka queue 延迟任务写回失败")
	})

	seen := make(map[string]struct{}, len(cfg.Queues))
	for _, q := range cfg.Queues {
		if q == "" {
			q = defaultQueueName
		}
		if _, ok := seen[q]; ok {
			continue
		}
		seen[q] = struct{}{}
		r := deps.newReader(k.topicFor(q))
		k.readers = append(k.readers, r)
		for i := 0; i < cfg.Workers; i++ {
			k.wg.Add(1)
			go k.consume(r)
		}
	}

	k.wg.Add(1)
	go func() {
		defer k.wg.Done()
		k.scheduler.Run()
	}()
	return k, nil
}

func buildDialer(cfg Config) *kafka.Dialer {
	d := &kafka.Dialer{
		Timeout:   cfg.DialTimeout,
		DualStack: true,
		ClientID:  "gofast-queue",
	}
	if cfg.Username != "" {
		d.SASLMechanism = plain.Mechanism{Username: cfg.Username, Password: cfg.Password}
	}
	return d
}

func (k *KafkaDriver) topicFor(queue string) string {
	if queue == "" || queue == defaultQueueName {
		return k.cfg.Topic
	}
	return k.cfg.Topic + "-" + queue
}

func (k *KafkaDriver) consume(r kafkaReader) {
	defer k.wg.Done()
	for {
		msg, err := r.FetchMessage(k.ctx)
		if err != nil {
			if k.ctx.Err() != nil {
				return
			}
			k.log.WithError(err).Warn("[GoFast] kafka queue 拉取消息失败，稍后重试")
			time.Sleep(200 * time.Millisecond)
			continue
		}

		var payload driverkit.Payload
		if err := json.Unmarshal(msg.Value, &payload); err != nil {
			k.log.Errorf("[GoFast] kafka queue 反序列化失败: %v", err)
			_ = r.CommitMessages(k.ctx, msg)
			continue
		}

		k.execute(payload)
		if err := r.CommitMessages(k.ctx, msg); err != nil && k.ctx.Err() == nil {
			k.log.WithError(err).Warn("[GoFast] kafka queue 提交位点失败")
		}
	}
}

func (k *KafkaDriver) execute(payload driverkit.Payload) {
	err := k.runPayload(payload)
	if err == nil {
		return
	}
	if payload.Attempts <= payload.Retry {
		payload.Attempts++
		backoff := time.Duration(payload.Attempts-1) * 500 * time.Millisecond
		k.log.WithError(err).
			WithField("job", payload.Signatures).
			WithField("attempt", payload.Attempts).
			Warn("[GoFast] kafka queue 任务失败，即将重试")
		k.scheduler.Schedule(payload, time.Now().Add(backoff))
		return
	}
	k.log.WithError(err).WithField("job", payload.Signatures).
		Errorf("[GoFast] kafka queue 任务重试 %d 次后仍失败，已丢弃", payload.Retry)
}

func (k *KafkaDriver) runPayload(payload driverkit.Payload) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("[GoFast] kafka queue job %v panic: %v", payload.Signatures, rec)
		}
	}()
	for _, rawJob := range payload.Jobs {
		rj, err := driverkit.ResolveJob(rawJob)
		if err != nil {
			return err
		}
		if err := rj.Handle("kafka"); err != nil {
			return err
		}
	}
	return nil
}

func (k *KafkaDriver) enqueue(p *driverkit.Pending) error {
	k.mu.Lock()
	if k.stopped {
		k.mu.Unlock()
		return errors.New("[GoFast] kafka queue: 队列已关闭，无法派发新任务")
	}
	k.mu.Unlock()

	sigs, rawJobs, err := driverkit.MarshalJobs(p.GetJobs())
	if err != nil {
		return fmt.Errorf("[GoFast] kafka queue marshal: %w", err)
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
		k.scheduler.Schedule(payload, d)
		return nil
	}
	return k.publish(k.ctx, payload)
}

func (k *KafkaDriver) publish(ctx context.Context, payload driverkit.Payload) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("[GoFast] kafka queue marshal payload: %w", err)
	}
	msg := kafka.Message{
		Topic: k.topicFor(payload.Queue),
		Key:   []byte(payload.Queue),
		Value: data,
		Time:  time.Now(),
	}
	if err := k.writer.WriteMessages(ctx, msg); err != nil {
		if ctx.Err() != nil {
			return errors.New("[GoFast] kafka queue: 队列已关闭，无法派发新任务")
		}
		return fmt.Errorf("[GoFast] kafka queue write: %w", err)
	}
	return nil
}

// Stop 优雅关闭：停止接收新任务，关闭消费者与生产者并等待协程退出。
func (k *KafkaDriver) Stop() {
	k.mu.Lock()
	if k.stopped {
		k.mu.Unlock()
		return
	}
	k.stopped = true
	k.cancel()
	k.mu.Unlock()

	if k.ps != nil {
		_ = k.ps.Close(context.Background())
	}
	for _, r := range k.readers {
		_ = r.Close()
	}
	_ = k.writer.Close()
	k.wg.Wait()
}
