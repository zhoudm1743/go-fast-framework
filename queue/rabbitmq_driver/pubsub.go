package rabbitmq_driver

import (
	"context"
	"encoding/json"
	"time"

	"github.com/rabbitmq/amqp091-go"
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/id"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

func (r *RabbitMQDriver) initPubSub() {
	runCtx, cancel := context.WithCancel(context.Background())
	r.ps = driverkit.NewPubSubRunner(3)
	r.ps.SetPrimaryUp(true)
	r.psCancel = cancel
	r.psSched = driverkit.NewRawScheduler(runCtx, func(ctx context.Context, m contracts.RawMessage) error {
		return r.publishRaw(ctx, m)
	}, nil)
	go r.psSched.Run()
	r.ps.OnSubscribe = func(topic string) {
		if r.psCtx != nil {
			r.startPubSubTopic(topic)
		}
	}
}

func (r *RabbitMQDriver) publishRaw(ctx context.Context, msg contracts.RawMessage) error {
	qname := r.queueName(msg.Topic)
	if err := r.ensureQueue(qname); err != nil {
		return err
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	r.pubMu.Lock()
	defer r.pubMu.Unlock()
	return r.pubCh.PublishWithContext(ctx, "", qname, false, false, amqp091.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp091.Persistent,
		Body:         data,
		Timestamp:    time.Now(),
	})
}

func (r *RabbitMQDriver) Publish(ctx context.Context, msg contracts.RawMessage) error {
	if msg.ID == "" {
		msg.ID = id.New()
	}
	msg.Attempt = 0
	if msg.Delay > 0 {
		r.psSched.Schedule(msg, time.Now().Add(msg.Delay))
		r.ps.Stats.Published.Add(1)
		return nil
	}
	if err := r.publishRaw(ctx, msg); err != nil {
		return err
	}
	r.ps.Stats.Published.Add(1)
	return nil
}

func (r *RabbitMQDriver) Subscribe(topic string, h contracts.MessageHandler, opts ...contracts.SubOption) {
	r.ps.Subscribe(topic, h, opts...)
}

func (r *RabbitMQDriver) Run(ctx context.Context) error {
	return r.ps.Run(ctx, func(ctx context.Context, subs map[string][]driverkit.Subscription) error {
		r.psMu.Lock()
		r.psCtx = ctx
		r.psMu.Unlock()
		defer func() {
			r.psMu.Lock()
			r.psCtx = nil
			r.psMu.Unlock()
		}()
		for topic := range subs {
			r.startPubSubTopic(topic)
		}
		<-ctx.Done()
		return nil
	})
}

func (r *RabbitMQDriver) startPubSubTopic(topic string) {
	r.psMu.Lock()
	defer r.psMu.Unlock()
	if r.psCtx == nil {
		return
	}
	if _, loaded := r.startedTopics.LoadOrStore(topic, true); loaded {
		return
	}
	ch, err := r.conn.Channel()
	if err != nil {
		r.log.WithError(err).Error("[GoFast] rabbitmq pubsub open channel failed")
		return
	}
	workers := 1
	if subs := r.ps.Subscriptions()[topic]; len(subs) > 0 {
		workers = subs[0].Config.Concurrency
	}
	_ = ch.Qos(workers*2, 0, false)
	qname := r.queueName(topic)
	if _, err := ch.QueueDeclare(qname, true, false, false, false, nil); err != nil {
		_ = ch.Close()
		return
	}
	r.declared.Store(qname, struct{}{})
	deliveries, err := ch.ConsumeWithContext(r.psCtx, qname, "", false, false, false, false, nil)
	if err != nil {
		_ = ch.Close()
		return
	}
	r.pubSubChMu.Lock()
	r.pubSubChannels = append(r.pubSubChannels, ch)
	r.pubSubChMu.Unlock()
	for i := 0; i < workers; i++ {
		r.ps.AddWorker(func(ctx context.Context) {
			for {
				select {
				case <-ctx.Done():
					return
				case d, ok := <-deliveries:
					if !ok {
						return
					}
					var msg contracts.RawMessage
					if err := json.Unmarshal(d.Body, &msg); err == nil {
						r.handlePubSub(ctx, topic, msg)
						_ = d.Ack(false)
					} else {
						_ = d.Nack(false, false)
					}
				}
			}
		})
	}
}

func (r *RabbitMQDriver) handlePubSub(ctx context.Context, topic string, msg contracts.RawMessage) {
	for _, sub := range r.ps.Subscriptions()[topic] {
		exec := &driverkit.MessageExecutor{
			Topic:     topic,
			Config:    sub.Config,
			Stats:     r.ps.Stats,
			BaseDelay: time.Second,
			Log:       r.log,
			ScheduleRetry: func(ctx context.Context, m contracts.RawMessage, d time.Duration) error {
				r.psSched.Schedule(m, time.Now().Add(d))
				return nil
			},
			WriteDLQ: func(ctx context.Context, env contracts.DLQEnvelope) error {
				data, err := json.Marshal(env)
				if err != nil {
					return err
				}
				return r.publishRaw(ctx, contracts.RawMessage{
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
			_ = r.publishRaw(ctx, msg)
		}
	}
}

func (r *RabbitMQDriver) Close(ctx context.Context) error {
	return r.ps.Close(ctx)
}

func (r *RabbitMQDriver) Stats() contracts.MessageStats {
	s := r.ps.Stats.Snapshot()
	s.PrimaryUp = true
	return s
}
