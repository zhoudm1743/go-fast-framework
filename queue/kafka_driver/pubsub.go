package kafka_driver

import (
	"context"
	"encoding/json"
	"time"

	"github.com/segmentio/kafka-go"
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/id"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

func (k *KafkaDriver) initPubSub() {
	runCtx, cancel := context.WithCancel(context.Background())
	k.ps = driverkit.NewPubSubRunner(3)
	k.ps.SetPrimaryUp(true)
	k.psCancel = cancel
	k.psSched = driverkit.NewRawScheduler(runCtx, func(ctx context.Context, m contracts.RawMessage) error {
		return k.writeRaw(ctx, m)
	}, nil)
	go k.psSched.Run()
	k.ps.OnSubscribe = func(topic string) {
		if k.psCtx != nil {
			k.startPubSubTopic(topic)
		}
	}
}

func (k *KafkaDriver) writeRaw(ctx context.Context, msg contracts.RawMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return k.writer.WriteMessages(ctx, kafka.Message{
		Topic: msg.Topic,
		Key:   []byte(msg.Key),
		Value: data,
		Time:  time.Now(),
	})
}

func (k *KafkaDriver) Publish(ctx context.Context, msg contracts.RawMessage) error {
	if msg.ID == "" {
		msg.ID = id.New()
	}
	msg.Attempt = 0
	if msg.Delay > 0 {
		k.psSched.Schedule(msg, time.Now().Add(msg.Delay))
		k.ps.Stats.Published.Add(1)
		return nil
	}
	if err := k.writeRaw(ctx, msg); err != nil {
		return err
	}
	k.ps.Stats.Published.Add(1)
	return nil
}

func (k *KafkaDriver) Subscribe(topic string, h contracts.MessageHandler, opts ...contracts.SubOption) {
	k.ps.Subscribe(topic, h, opts...)
}

func (k *KafkaDriver) Run(ctx context.Context) error {
	return k.ps.Run(ctx, func(ctx context.Context, subs map[string][]driverkit.Subscription) error {
		k.psMu.Lock()
		k.psCtx = ctx
		k.psMu.Unlock()
		defer func() {
			k.psMu.Lock()
			k.psCtx = nil
			k.psMu.Unlock()
		}()
		for topic := range subs {
			k.startPubSubTopic(topic)
		}
		<-ctx.Done()
		return nil
	})
}

func (k *KafkaDriver) startPubSubTopic(topic string) {
	k.psMu.Lock()
	defer k.psMu.Unlock()
	if k.psCtx == nil {
		return
	}
	if _, loaded := k.startedTopics.LoadOrStore(topic, true); loaded {
		return
	}
	workers := 1
	if subs := k.ps.Subscriptions()[topic]; len(subs) > 0 {
		workers = subs[0].Config.Concurrency
	}
	r := k.deps.newReader(topic)
	k.ps.AddWorker(func(ctx context.Context) {
		<-ctx.Done()
		_ = r.Close()
	})
	for i := 0; i < workers; i++ {
		k.ps.AddWorker(func(ctx context.Context) {
			for {
				m, err := r.FetchMessage(ctx)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					time.Sleep(200 * time.Millisecond)
					continue
				}
				var msg contracts.RawMessage
				if err := json.Unmarshal(m.Value, &msg); err == nil {
					k.handlePubSub(ctx, topic, msg)
				}
				_ = r.CommitMessages(ctx, m)
			}
		})
	}
}

func (k *KafkaDriver) handlePubSub(ctx context.Context, topic string, msg contracts.RawMessage) {
	for _, sub := range k.ps.Subscriptions()[topic] {
		exec := &driverkit.MessageExecutor{
			Topic:     topic,
			Config:    sub.Config,
			Stats:     k.ps.Stats,
			BaseDelay: time.Second,
			Log:       k.log,
			ScheduleRetry: func(ctx context.Context, m contracts.RawMessage, d time.Duration) error {
				k.psSched.Schedule(m, time.Now().Add(d))
				return nil
			},
			WriteDLQ: func(ctx context.Context, env contracts.DLQEnvelope) error {
				data, err := json.Marshal(env)
				if err != nil {
					return err
				}
				return k.writeRaw(ctx, contracts.RawMessage{
					ID:        id.New(),
					Topic:     topic + ".dlq",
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
			_ = k.writeRaw(ctx, msg)
		}
	}
}

func (k *KafkaDriver) Close(ctx context.Context) error {
	return k.ps.Close(ctx)
}

func (k *KafkaDriver) Stats() contracts.MessageStats {
	s := k.ps.Stats.Snapshot()
	s.PrimaryUp = true
	return s
}
