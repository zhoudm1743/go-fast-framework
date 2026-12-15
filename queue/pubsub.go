package queue

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/id"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

func (m *manager) Publish(ctx context.Context, msg contracts.RawMessage) error {
	if msg.ID == "" {
		msg.ID = id.New()
	}
	msg.Attempt = 0
	if msg.Delay > 0 {
		m.msgSched.Schedule(msg, time.Now().Add(msg.Delay))
		m.ps.Stats.Published.Add(1)
		return nil
	}
	if err := m.routeLocal(ctx, msg); err != nil {
		return err
	}
	m.ps.Stats.Published.Add(1)
	return nil
}

func (m *manager) routeLocal(ctx context.Context, msg contracts.RawMessage) error {
	select {
	case m.msgCh <- msg:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-m.stopCh:
		return errors.New("[GoFast] queue: 队列已关闭，无法发布消息")
	}
}

func (m *manager) Subscribe(topic string, h contracts.MessageHandler, opts ...contracts.SubOption) {
	m.ps.Subscribe(topic, h, opts...)
}

func (m *manager) Run(ctx context.Context) error {
	return m.ps.Run(ctx, func(ctx context.Context, _ map[string][]driverkit.Subscription) error {
		for i := 0; i < m.workers; i++ {
			m.ps.AddWorker(m.consumeLocal)
		}
		<-ctx.Done()
		return nil
	})
}

func (m *manager) consumeLocal(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-m.msgCh:
			subs := m.ps.Subscriptions()[msg.Topic]
			if len(subs) == 0 {
				continue
			}
			for _, sub := range subs {
				sub := sub
				exec := &driverkit.MessageExecutor{
					Topic:     msg.Topic,
					Config:    sub.Config,
					Stats:     m.ps.Stats,
					BaseDelay: time.Second,
					Log:       m.log,
					ScheduleRetry: func(ctx context.Context, rm contracts.RawMessage, d time.Duration) error {
						m.msgSched.Schedule(rm, time.Now().Add(d))
						return nil
					},
					WriteDLQ: func(ctx context.Context, env contracts.DLQEnvelope) error {
						data, err := json.Marshal(env)
						if err != nil {
							return err
						}
						return m.Publish(ctx, contracts.RawMessage{
							Topic:     env.OriginalTopic + ".dlq",
							Key:       env.Message.Key,
							RequestID: env.Message.RequestID,
							Payload:   data,
						})
					},
				}
				if exec.Process(ctx, msg, sub.Handler) == driverkit.ActionNack {
					select {
					case <-ctx.Done():
						return
					case <-time.After(time.Second):
					}
					_ = m.routeLocal(ctx, msg)
				}
			}
		}
	}
}

func (m *manager) Close(ctx context.Context) error {
	return m.ps.Close(ctx)
}

func (m *manager) Stats() contracts.MessageStats {
	s := m.ps.Stats.Snapshot()
	s.PrimaryUp = true
	return s
}
