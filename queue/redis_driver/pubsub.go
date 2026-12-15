package redis_driver

import (
	"context"
	"encoding/json"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/id"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

const moveDueLua = `
local items = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1], 'LIMIT', 0, 100)
for i = 1, #items do
  redis.call('ZREM', KEYS[1], items[i])
  redis.call('LPUSH', KEYS[2], items[i])
end
return #items
`

func (r *RedisDriver) mqKey(topic string) string      { return r.prefix + ":mq:" + topic }
func (r *RedisDriver) mqDelayKey(topic string) string { return r.prefix + ":mq:" + topic + ":delay" }

func (r *RedisDriver) initPubSub() {
	r.ps = driverkit.NewPubSubRunner(3)
	r.ps.SetPrimaryUp(true)
	r.ps.OnSubscribe = func(topic string) {
		if r.psCtx != nil {
			r.startTopicWorkers(topic)
		}
	}
}

func (r *RedisDriver) Publish(ctx context.Context, msg contracts.RawMessage) error {
	if msg.ID == "" {
		msg.ID = id.New()
	}
	msg.Attempt = 0
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if msg.Delay > 0 {
		err = r.client.ZAdd(ctx, r.mqDelayKey(msg.Topic), redis.Z{
			Score:  float64(time.Now().Add(msg.Delay).UnixMilli()),
			Member: data,
		}).Err()
	} else {
		err = r.client.LPush(ctx, r.mqKey(msg.Topic), data).Err()
	}
	if err != nil {
		return err
	}
	r.ps.Stats.Published.Add(1)
	return nil
}

func (r *RedisDriver) Subscribe(topic string, h contracts.MessageHandler, opts ...contracts.SubOption) {
	r.ps.Subscribe(topic, h, opts...)
}

func (r *RedisDriver) Run(ctx context.Context) error {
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
			r.startTopicWorkers(topic)
		}
		r.ps.AddWorker(r.runDelayMover)
		<-ctx.Done()
		return nil
	})
}

func (r *RedisDriver) startTopicWorkers(topic string) {
	r.psMu.Lock()
	defer r.psMu.Unlock()
	if r.psCtx == nil {
		return
	}
	if _, loaded := r.startedTopics.LoadOrStore(topic, true); loaded {
		return
	}
	workers := 1
	if subs := r.ps.Subscriptions()[topic]; len(subs) > 0 {
		workers = subs[0].Config.Concurrency
	}
	for i := 0; i < workers; i++ {
		r.ps.AddWorker(func(ctx context.Context) {
			for {
				res, err := r.client.BLPop(ctx, time.Second, r.mqKey(topic)).Result()
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					continue
				}
				if len(res) == 2 {
					r.handlePubSub(ctx, topic, []byte(res[1]))
				}
			}
		})
	}
}

func (r *RedisDriver) handlePubSub(ctx context.Context, topic string, raw []byte) {
	var msg contracts.RawMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		r.log.Errorf("[GoFast] redis pubsub unmarshal: %v", err)
		return
	}
	for _, sub := range r.ps.Subscriptions()[topic] {
		exec := &driverkit.MessageExecutor{
			Topic:     topic,
			Config:    sub.Config,
			Stats:     r.ps.Stats,
			BaseDelay: time.Second,
			Log:       r.log,
			ScheduleRetry: func(ctx context.Context, m contracts.RawMessage, d time.Duration) error {
				data, err := json.Marshal(m)
				if err != nil {
					return err
				}
				return r.client.ZAdd(ctx, r.mqDelayKey(topic), redis.Z{
					Score:  float64(time.Now().Add(d).UnixMilli()),
					Member: data,
				}).Err()
			},
			WriteDLQ: func(ctx context.Context, env contracts.DLQEnvelope) error {
				data, err := json.Marshal(env)
				if err != nil {
					return err
				}
				wrapped, err := json.Marshal(contracts.RawMessage{
					ID:        id.New(),
					Topic:     topic + ".dlq",
					Key:       env.Message.Key,
					RequestID: env.Message.RequestID,
					Payload:   data,
				})
				if err != nil {
					return err
				}
				return r.client.LPush(ctx, r.mqKey(topic+".dlq"), wrapped).Err()
			},
		}
		if exec.Process(ctx, msg, sub.Handler) == driverkit.ActionNack {
			select {
			case <-ctx.Done():
				_ = r.client.LPush(context.Background(), r.mqKey(topic), raw)
				return
			case <-time.After(time.Second):
			}
			_ = r.client.LPush(ctx, r.mqKey(topic), raw)
		}
	}
}

func (r *RedisDriver) runDelayMover(ctx context.Context) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now().UnixMilli()
			for topic := range r.ps.Subscriptions() {
				_ = r.client.Eval(ctx, moveDueLua, []string{r.mqDelayKey(topic), r.mqKey(topic)}, now).Err()
			}
		}
	}
}

func (r *RedisDriver) Close(ctx context.Context) error {
	return r.ps.Close(ctx)
}

func (r *RedisDriver) Stats() contracts.MessageStats {
	s := r.ps.Stats.Snapshot()
	s.PrimaryUp = true
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	for topic := range r.ps.Subscriptions() {
		n, err := r.client.LLen(ctx, r.mqKey(topic)).Result()
		if err == nil {
			z, err := r.client.ZCard(ctx, r.mqDelayKey(topic)).Result()
			if err == nil {
				s.FallbackDepth[topic] = int(n + z)
			}
		}
	}
	return s
}
