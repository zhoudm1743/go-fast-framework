package contracts

import (
	"context"
	"time"
)

// ── 队列系统契约 ────────────────────────────────────────────────────────

// QueueArg 队列任务参数。
type QueueArg struct {
	Type  string // 数据类型，如 "string"、"int"
	Value any    // 实际值
}

// QueueJob 队列任务接口。
type QueueJob interface {
	// Signature 任务唯一标识。
	Signature() string
	// Handle 执行任务。
	Handle(args ...any) error
}

// QueueChain 任务链条目。
type QueueChain struct {
	Job  QueueJob
	Args []QueueArg
}

// QueuePending 待派发任务（Builder 模式）。
type QueuePending interface {
	// OnQueue 指定队列名。
	OnQueue(queue string) QueuePending
	// OnConnection 指定连接名。
	OnConnection(connection string) QueuePending
	// Delay 延迟到指定时间后处理。
	Delay(delay time.Time) QueuePending
	// Retry 失败后的最大重试次数（不含首次执行；默认 0 表示不重试）。
	Retry(times int) QueuePending
	// Dispatch 推送到队列异步执行。
	Dispatch() error
	// DispatchSync 同步立即执行（不走队列）。
	DispatchSync() error
}

// ── 消息（Topic / Pub-Sub）模型 ─────────────────────────────────────────

// RawMessage 消息模型。
type RawMessage struct {
	ID        string        `json:"id"`         // 框架生成的消息 ID（时序，消费日志用）
	RequestID string        `json:"request_id"` // 业务链路 ID：协议入口生成，全链路透传（幂等/日志/落库）
	Topic     string        `json:"topic"`      // 主题
	Key       string        `json:"key"`        // 业务键（订单号），路由分区 + 排查用；不要求全局有序
	Type      string        `json:"type"`       // 子类型（一个 Topic 下可细分）
	Payload   []byte        `json:"payload"`    // JSON 序列化业务体
	Delay     time.Duration `json:"delay"`      // 延时投递（仅发布时有效）
	Attempt   int           `json:"attempt"`    // 已重试次数（框架维护，首次为 0）
}

// MessageHandler 消息处理器；返回 nil 表示成功（Ack），返回 error 触发重试/DLQ。
type MessageHandler func(ctx context.Context, msg RawMessage) error

// Deduper 消费端幂等钩子：框架在调用 handler 前先执行；skip=true 时直接 Ack 跳过 handler。
type Deduper func(ctx context.Context, msg RawMessage) (skip bool, err error)

// SubscribeConfig 订阅参数。
type SubscribeConfig struct {
	Concurrency int     // 每个消费通道的并发协程数，默认 1
	MaxRetries  int     // 最大重试次数（不含首次执行）；默认 3
	Deduper     Deduper // 可选消费端幂等钩子
}

// SubOption 订阅配置项。
type SubOption func(*SubscribeConfig)

// WithConcurrency 设置消费并发协程数（>0 生效）。
func WithConcurrency(n int) SubOption {
	return func(c *SubscribeConfig) {
		if n > 0 {
			c.Concurrency = n
		}
	}
}

// WithMaxRetries 设置最大重试次数（>=0 生效，不含首次执行）。
func WithMaxRetries(n int) SubOption {
	return func(c *SubscribeConfig) {
		if n >= 0 {
			c.MaxRetries = n
		}
	}
}

// WithDeduper 挂载消费端幂等钩子（如 Redis SET NX proc/done）。
func WithDeduper(d Deduper) SubOption {
	return func(c *SubscribeConfig) {
		c.Deduper = d
	}
}

// MessageStats 消息运行指标快照。
type MessageStats struct {
	PrimaryUp     bool           `json:"primary_up"`     // 主通道当前是否可用
	FallbackDepth map[string]int `json:"fallback_depth"` // topic -> 兜底通道待消费 + 待到期消息数
	SpillDepth    int            `json:"spill_depth"`    // 本地磁盘待回补文件数
	Published     uint64         `json:"published"`      // Publish 受理成功总数
	Consumed      uint64         `json:"consumed"`       // handler 成功总数
	Retried       uint64         `json:"retried"`        // 进入重试次数
	DLQed         uint64         `json:"dlqed"`          // 进入 DLQ 总数
	DedupSkipped  uint64         `json:"dedup_skipped"`  // 幂等跳过总数
}

// DLQEnvelope 死信载荷：写入 <topic>.dlq 的 JSON 结构。
type DLQEnvelope struct {
	OriginalTopic string     `json:"original_topic"`
	Error         string     `json:"error"`
	Attempt       int        `json:"attempt"`
	FailedAt      time.Time  `json:"failed_at"`
	Message       RawMessage `json:"message"`
}

// Queue 队列服务契约（facades.Queue() 返回此接口）。
//
// 同时支持两种模式：
//   - 任务模式：Job / Chain 派发 QueueJob（供 notify / event / 业务任务使用）
//   - 消息模式：Publish / Subscribe / Run / Close / Stats（Topic 消息收发、延时、重试、DLQ）
type Queue interface {
	// Job 创建单个任务的待派发对象。
	Job(job QueueJob, args []QueueArg) QueuePending
	// Chain 创建链式任务的待派发对象。
	Chain(jobs []QueueChain) QueuePending

	// Publish 发布消息；高可靠驱动（messaging）下成功返回即代表已受理不丢。
	Publish(ctx context.Context, msg RawMessage) error
	// Subscribe 订阅主题；可在 Run 前后调用。
	Subscribe(topic string, h MessageHandler, opts ...SubOption)
	// Run 启动消息消费循环并阻塞直至 ctx 取消或 Close 被调用。
	Run(ctx context.Context) error
	// Close 优雅关闭：停止拉取新消息，等待在途 handler 完成后释放资源。
	Close(ctx context.Context) error
	// Stats 返回消息运行指标快照（非阻塞）。
	Stats() MessageStats
}
