package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/id"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

const internalJobTopic = "__gofast_jobs"

// Config 高可靠消息引擎配置（对应 queue.messaging.*）。
type Config struct {
	QueuePrefix     string        // 队列与 Redis key 前缀，默认 hycharge
	RabbitMQURL     string        // 必填，主通道 AMQP 地址
	Exchange        string        // topic 交换机，默认 hycharge.exchange
	ReconnectDelay  time.Duration // 主通道断线重连间隔，默认 3s
	PublishTimeout  time.Duration // 主通道单次 Confirm 超时，默认 2s
	RedisAddr       string        // 必填，兜底与统一延时 Redis 地址（host:port）
	RedisPassword   string        // Redis 密码（由 config.yaml 注入）
	RedisDB         int           // Redis DB
	SpillDir        string        // 磁盘兜底目录，默认 storage/spill/messaging
	DelayPoll       time.Duration // 延时 ZSET 轮询间隔，默认 200ms
	MaxRetries      int           // 默认最大重试次数（不含首次），默认 3
	RetryBaseDelay  time.Duration // 指数退避基数，默认 1s
	ShutdownTimeout time.Duration // 优雅停机等待在途任务上限，默认 10s
}

// Engine 高可靠消息引擎（实现 contracts.Queue）：
// 发布按 RabbitMQ → Redis → 磁盘 spill 三级兜底；每 Topic 双 consumer 执行同一 handler。
type Engine struct {
	log     contracts.Log
	cfg     Config
	primary primaryTransport
	redis   *redisFallback
	spill   *spillStore
	ps      *driverkit.PubSubRunner

	primaryUp     atomic.Bool
	fallbackDepth atomic.Value // map[string]int
	spillDepth    atomic.Int64
	closed        atomic.Bool
	closeOnce     sync.Once
	startedTopics sync.Map
}

// New 创建高可靠消息引擎。
func New(log contracts.Log, cfg Config) (*Engine, error) {
	if cfg.RabbitMQURL == "" {
		return nil, errors.New("[GoFast] messaging: rabbitmq.url 不能为空")
	}
	if cfg.RedisAddr == "" {
		return nil, errors.New("[GoFast] messaging: redis.addr 不能为空")
	}
	return newWithTransports(log, cfg, nil, nil)
}

func newWithTransports(log contracts.Log, cfg Config, primary primaryTransport, _ any) (*Engine, error) {
	if log == nil {
		return nil, errors.New("[GoFast] messaging: log 不能为 nil")
	}
	if cfg.QueuePrefix == "" {
		cfg.QueuePrefix = "hycharge"
	}
	if cfg.Exchange == "" {
		cfg.Exchange = "hycharge.exchange"
	}
	if cfg.ReconnectDelay <= 0 {
		cfg.ReconnectDelay = 3 * time.Second
	}
	if cfg.PublishTimeout <= 0 {
		cfg.PublishTimeout = 2 * time.Second
	}
	if cfg.SpillDir == "" {
		cfg.SpillDir = "storage/spill/messaging"
	}
	if cfg.DelayPoll <= 0 {
		cfg.DelayPoll = 200 * time.Millisecond
	}
	if cfg.MaxRetries <= 0 {
		cfg.MaxRetries = 3
	}
	if cfg.RetryBaseDelay <= 0 {
		cfg.RetryBaseDelay = time.Second
	}
	if cfg.ShutdownTimeout <= 0 {
		cfg.ShutdownTimeout = 10 * time.Second
	}

	if primary == nil {
		primary = newAMQPPrimary(cfg, log)
	}
	e := &Engine{
		log:     log,
		cfg:     cfg,
		primary: primary,
		redis:   newRedisFallback(cfg),
		spill:   newSpillStore(cfg.SpillDir),
		ps:      driverkit.NewPubSubRunner(cfg.MaxRetries),
	}
	e.fallbackDepth.Store(map[string]int{})
	e.ps.OnSubscribe = func(topic string) {
		e.ensureTopic(e.ps.Context(), topic)
	}
	return e, nil
}

// Publish 发布消息：RabbitMQ → Redis → 磁盘 spill 三级兜底，成功返回即代表已受理。
func (e *Engine) Publish(ctx context.Context, msg contracts.RawMessage) error {
	if e.closed.Load() {
		return errors.New("[GoFast] messaging: 引擎已关闭")
	}
	if msg.Topic == "" {
		return errors.New("[GoFast] messaging: Topic 不能为空")
	}
	if msg.ID == "" {
		msg.ID = id.New()
	}
	msg.Attempt = 0

	if msg.Delay > 0 {
		due := time.Now().Add(msg.Delay)
		if err := e.redis.EnqueueDelay(ctx, msg, due); err == nil {
			e.ps.Stats.Published.Add(1)
			e.logMessage("fallback", msg, "延时消息已写入 Redis ZSET")
			return nil
		}
		if err := e.spill.Write(msg, due, "delay_redis_unavailable"); err != nil {
			return fmt.Errorf("[GoFast] messaging: 三级存储均不可用（延时 Redis: %v；spill: %w）", err, err)
		}
		e.ps.Stats.Published.Add(1)
		e.spillDepth.Add(1)
		e.logMessage("spill", msg, "延时消息已落磁盘 spill")
		return nil
	}

	if e.primary.Up() {
		if err := e.primary.Publish(ctx, msg); err == nil {
			e.ps.Stats.Published.Add(1)
			e.logMessage("primary", msg, "消息已发布到 RabbitMQ")
			return nil
		} else {
			e.log.WithError(err).WithField("topic", msg.Topic).Warn("[GoFast] messaging: 主通道发布失败，降级 Redis")
		}
	}

	if err := e.redis.Enqueue(ctx, msg); err == nil {
		e.ps.Stats.Published.Add(1)
		e.logMessage("fallback", msg, "消息已落 Redis 兜底队列")
		return nil
	}

	if err := e.spill.Write(msg, time.Time{}, "primary_and_redis_unavailable"); err != nil {
		return fmt.Errorf("[GoFast] messaging: 三级存储均不可用，消息未受理（spill: %w）", err)
	}
	e.ps.Stats.Published.Add(1)
	e.spillDepth.Add(1)
	e.logMessage("spill", msg, "主通道与 Redis 均不可用，消息已落磁盘 spill")
	return nil
}

func (e *Engine) Subscribe(topic string, h contracts.MessageHandler, opts ...contracts.SubOption) {
	e.ps.Subscribe(topic, h, opts...)
}

func (e *Engine) Run(ctx context.Context) error {
	return e.ps.Run(ctx, func(ctx context.Context, subs map[string][]driverkit.Subscription) error {
		e.ps.AddWorker(func(ctx context.Context) {
			_ = e.primary.Run(ctx, func(c context.Context, topic string, body []byte, ack func() error, nack func(bool) error) {
				e.deliver(c, "primary", topic, body, ack, nack)
			})
		})
		e.ps.AddWorker(e.runSpillReplayer)
		e.ps.AddWorker(e.runStatsRefresher)

		e.ensureTopic(ctx, internalJobTopic)
		for topic := range subs {
			e.ensureTopic(ctx, topic)
		}

		<-ctx.Done()
		return nil
	})
}

func (e *Engine) ensureTopic(ctx context.Context, topic string) {
	if topic == "" || ctx == nil {
		return
	}
	if _, loaded := e.startedTopics.LoadOrStore(topic, true); loaded {
		return
	}
	workers := 1
	if topic == internalJobTopic {
		workers = 4
	} else if subs := e.ps.Subscriptions()[topic]; len(subs) > 0 {
		workers = subs[0].Config.Concurrency
	}
	e.primary.EnsureTopic(topic)
	e.redis.startWorker(ctx, topic, workers, func(c context.Context, t string, body []byte, ack func() error, nack func(bool) error) {
		e.deliver(c, "fallback", t, body, ack, nack)
	})
	e.redis.startMover(ctx, topic)
}

func (e *Engine) deliver(ctx context.Context, channel, topic string, body []byte, ack func() error, nack func(bool) error) {
	var msg contracts.RawMessage
	if err := json.Unmarshal(body, &msg); err != nil {
		e.log.WithError(err).WithField("channel", channel).Error("[GoFast] messaging: 消息反序列化失败，丢弃毒丸")
		_ = ack()
		return
	}
	if msg.Topic == "" {
		msg.Topic = topic
	}

	fields := []any{"topic", msg.Topic, "key", msg.Key, "request_id", msg.RequestID, "msg_id", msg.ID, "channel", channel, "attempt", msg.Attempt}

	if topic == internalJobTopic {
		var batch driverkit.Payload
		if err := json.Unmarshal(msg.Payload, &batch); err != nil {
			_ = ack()
			return
		}
		chains, err := driverkit.ResolveChains(batch)
		if err == nil {
			err = driverkit.ExecChain(chains, "messaging")
		}
		if err == nil {
			_ = ack()
			return
		}
		if msg.Attempt < batch.Retry {
			msg.Attempt++
			if e.redis.EnqueueDelay(ctx, msg, time.Now().Add(driverkit.Backoff(e.cfg.RetryBaseDelay, msg.Attempt))) == nil {
				_ = ack()
				return
			}
		}
		e.log.WithError(err).Error("[GoFast] messaging: 内部任务执行失败")
		_ = nack(true)
		return
	}

	subs := e.ps.Subscriptions()[topic]
	if len(subs) == 0 {
		_ = ack()
		return
	}

	for _, sub := range subs {
		exec := &driverkit.MessageExecutor{
			Topic:     topic,
			Config:    sub.Config,
			Stats:     e.ps.Stats,
			BaseDelay: e.cfg.RetryBaseDelay,
			Log:       e.log,
			ScheduleRetry: func(c context.Context, m contracts.RawMessage, d time.Duration) error {
				return e.redis.EnqueueDelay(c, m, time.Now().Add(d))
			},
			WriteDLQ: func(c context.Context, env contracts.DLQEnvelope) error {
				return e.writeDLQ(c, env)
			},
		}
		if exec.Process(ctx, msg, sub.Handler) == driverkit.ActionNack {
			select {
			case <-ctx.Done():
				_ = nack(true)
				return
			case <-time.After(driverkit.Backoff(e.cfg.RetryBaseDelay, msg.Attempt+1)):
			}
			if err := nack(true); err != nil {
				e.log.Error("[GoFast] messaging: 重投失败", fields, err)
			}
			return
		}
	}
	_ = ack()
}

func (e *Engine) writeDLQ(ctx context.Context, env contracts.DLQEnvelope) error {
	data, err := json.Marshal(env)
	if err != nil {
		return err
	}
	dlqMsg := contracts.RawMessage{
		ID:        id.New(),
		Topic:     env.OriginalTopic + ".dlq",
		Key:       env.Message.Key,
		RequestID: env.Message.RequestID,
		Payload:   data,
	}
	if e.primary.Up() {
		if err := e.primary.Publish(ctx, dlqMsg); err == nil {
			return nil
		}
	}
	if err := e.redis.Enqueue(ctx, dlqMsg); err == nil {
		return nil
	}
	return e.spill.Write(dlqMsg, time.Time{}, "dlq_all_channels_down")
}

func (e *Engine) runSpillReplayer(ctx context.Context) {
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			recs, err := e.spill.List()
			if err != nil || len(recs) == 0 {
				continue
			}
			for _, rec := range recs {
				if ctx.Err() != nil {
					return
				}
				var ok bool
				if !rec.DueAt.IsZero() && time.Now().Before(rec.DueAt) {
					ok = e.redis.EnqueueDelay(ctx, rec.Message, rec.DueAt) == nil
				} else if e.primary.Up() {
					ok = e.primary.Publish(ctx, rec.Message) == nil
					if !ok {
						ok = e.redis.Enqueue(ctx, rec.Message) == nil
					}
				} else {
					ok = e.redis.Enqueue(ctx, rec.Message) == nil
				}
				if ok {
					if err := e.spill.Remove(rec.Path); err == nil {
						e.spillDepth.Add(-1)
						e.logMessage("spill", rec.Message, "spill 消息已回补")
					}
				}
			}
		}
	}
}

func (e *Engine) runStatsRefresher(ctx context.Context) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.primaryUp.Store(e.primary.Up())
			topics := make([]string, 0)
			for t := range e.ps.Subscriptions() {
				topics = append(topics, t)
			}
			e.fallbackDepth.Store(e.redis.Depths(topics))
			e.spillDepth.Store(int64(e.spill.Depth()))
		}
	}
}

func (e *Engine) Stats() contracts.MessageStats {
	s := e.ps.Stats.Snapshot()
	s.PrimaryUp = e.primary.Up()
	if m, ok := e.fallbackDepth.Load().(map[string]int); ok {
		s.FallbackDepth = m
	}
	s.SpillDepth = int(e.spillDepth.Load())
	return s
}

func (e *Engine) Close(ctx context.Context) error {
	var err error
	e.closeOnce.Do(func() {
		e.closed.Store(true)
		err = e.ps.Close(ctx)
		_ = e.primary.Close()
		_ = e.redis.Close()
	})
	return err
}

func (e *Engine) logMessage(channel string, msg contracts.RawMessage, text string) {
	if channel == "primary" {
		return // 主通道正常路径不刷 Info 日志，降级/兜底才记录
	}
	e.log.WithField("topic", msg.Topic).
		WithField("key", msg.Key).
		WithField("request_id", msg.RequestID).
		WithField("msg_id", msg.ID).
		WithField("channel", channel).
		Debug("[GoFast] messaging: " + text)
}

// ── Job / Chain 任务模式兼容 ──────────────────────────────────────────

const defaultJobQueue = "default"

func (e *Engine) Job(job contracts.QueueJob, args []contracts.QueueArg) contracts.QueuePending {
	return driverkit.NewPending(e, defaultJobQueue, "messaging", []contracts.QueueChain{{Job: job, Args: args}})
}

func (e *Engine) Chain(jobs []contracts.QueueChain) contracts.QueuePending {
	return driverkit.NewPending(e, defaultJobQueue, "messaging", jobs)
}

func (e *Engine) Enqueue(p *driverkit.Pending) error {
	sigs, raws, err := driverkit.MarshalJobs(p.GetJobs())
	if err != nil {
		return err
	}
	payload, err := json.Marshal(driverkit.Payload{
		Signatures: sigs,
		Jobs:       raws,
		Queue:      p.GetQueue(),
		Retry:      p.GetRetry(),
		Attempts:   1,
		CreatedAt:  time.Now().Unix(),
	})
	if err != nil {
		return err
	}
	msg := contracts.RawMessage{
		Topic:     internalJobTopic,
		Key:       p.GetQueue(),
		RequestID: id.New(),
		Payload:   payload,
	}
	if !p.GetDelay().IsZero() && time.Until(p.GetDelay()) > 0 {
		msg.Delay = time.Until(p.GetDelay())
	}
	return e.Publish(context.Background(), msg)
}
