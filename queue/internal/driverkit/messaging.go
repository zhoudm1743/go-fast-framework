package driverkit

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/zhoudm1743/go-fast-framework/contracts"
)

// ApplySubOptions 应用订阅选项；defaultRetries 为未显式指定 MaxRetries 时的默认值。
func ApplySubOptions(defaultRetries int, opts []contracts.SubOption) contracts.SubscribeConfig {
	cfg := contracts.SubscribeConfig{
		Concurrency: 1,
		MaxRetries:  defaultRetries,
	}
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 1
	}
	return cfg
}

// Backoff 计算指数退避时长：base * 2^(attempt-1)，上限 1 小时（防溢出）。
func Backoff(base time.Duration, attempt int) time.Duration {
	if base <= 0 {
		base = time.Second
	}
	if attempt <= 1 {
		return base
	}
	if attempt > 20 {
		return time.Hour
	}
	d := base << (attempt - 1)
	if d > time.Hour || d <= 0 {
		return time.Hour
	}
	return d
}

// MessageStatsCounter 原子指标计数器。
type MessageStatsCounter struct {
	Published    atomic.Uint64
	Consumed     atomic.Uint64
	Retried      atomic.Uint64
	DLQed        atomic.Uint64
	DedupSkipped atomic.Uint64
}

// Snapshot 导出计数器快照。
func (c *MessageStatsCounter) Snapshot() contracts.MessageStats {
	return contracts.MessageStats{
		FallbackDepth: map[string]int{},
		Published:     c.Published.Load(),
		Consumed:      c.Consumed.Load(),
		Retried:       c.Retried.Load(),
		DLQed:         c.DLQed.Load(),
		DedupSkipped:  c.DedupSkipped.Load(),
	}
}

// DeliveryAction 告诉底层消费者对该投递执行 Ack 还是 Nack(requeue)。
type DeliveryAction int

const (
	ActionAck DeliveryAction = iota
	ActionNack
)

// MessageExecutor 统一的 Deduper → Handler → 重试 / DLQ 执行管线。
type MessageExecutor struct {
	Topic         string
	Config        contracts.SubscribeConfig
	Stats         *MessageStatsCounter
	BaseDelay     time.Duration
	Log           contracts.Log
	ScheduleRetry func(ctx context.Context, msg contracts.RawMessage, delay time.Duration) error
	WriteDLQ      func(ctx context.Context, env contracts.DLQEnvelope) error
}

// Process 执行一条消息；handler 为当前 Topic 注册的处理器。
func (e *MessageExecutor) Process(ctx context.Context, msg contracts.RawMessage, handler contracts.MessageHandler) (act DeliveryAction) {
	var execErr error
	skipped := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				execErr = fmt.Errorf("[GoFast] queue message %s panic: %v", msg.ID, r)
			}
		}()
		if e.Config.Deduper != nil {
			skip, err := e.Config.Deduper(ctx, msg)
			if err != nil {
				execErr = fmt.Errorf("deduper: %w", err)
				return
			}
			if skip {
				skipped = true
				e.Stats.DedupSkipped.Add(1)
				return
			}
		}
		execErr = handler(ctx, msg)
	}()

	if execErr == nil {
		if !skipped {
			e.Stats.Consumed.Add(1)
		}
		return ActionAck
	}

	if msg.Attempt < e.Config.MaxRetries {
		msg.Attempt++
		delay := Backoff(e.BaseDelay, msg.Attempt)
		var scheduleErr error
		if e.ScheduleRetry != nil {
			if scheduleErr = e.ScheduleRetry(ctx, msg, delay); scheduleErr == nil {
				e.Stats.Retried.Add(1)
				return ActionAck
			}
		}
		if e.Log != nil {
			e.Log.WithError(execErr).
				WithField("topic", msg.Topic).
				WithField("key", msg.Key).
				WithField("request_id", msg.RequestID).
				WithField("attempt", msg.Attempt).
				WithField("retry_store_error", scheduleErr).
				Warn("[GoFast] queue message 处理失败，退避后重投")
		}
		return ActionNack
	}

	env := contracts.DLQEnvelope{
		OriginalTopic: msg.Topic,
		Error:         execErr.Error(),
		Attempt:       msg.Attempt,
		FailedAt:      time.Now(),
		Message:       msg,
	}
	var dlqErr error
	if e.WriteDLQ != nil {
		if dlqErr = e.WriteDLQ(ctx, env); dlqErr == nil {
			e.Stats.DLQed.Add(1)
			return ActionAck
		}
	}
	if e.Log != nil {
		e.Log.WithError(execErr).
			WithField("topic", msg.Topic).
			WithField("key", msg.Key).
			WithField("request_id", msg.RequestID).
			WithField("attempt", msg.Attempt).
			WithField("dlq_store_error", dlqErr).
			Error("[GoFast] queue message 重试耗尽且 DLQ 写入失败，重新入队")
	}
	return ActionNack
}
