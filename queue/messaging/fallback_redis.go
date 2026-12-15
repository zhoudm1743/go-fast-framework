package messaging

import (
	"context"
	"encoding/json"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/id"
)

const moveDueLua = `
local items = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1], 'LIMIT', 0, 100)
for i = 1, #items do
  redis.call('ZREM', KEYS[1], items[i])
  redis.call('LPUSH', KEYS[2], items[i])
end
return #items
`

// redisFallback 兜底与统一延时通道：List 待消费 + ZSET 延时/重试。
type redisFallback struct {
	client    *redis.Client
	prefix    string
	delayPoll time.Duration
}

func newRedisFallback(cfg Config) *redisFallback {
	return &redisFallback{
		client: redis.NewClient(&redis.Options{
			Addr:     cfg.RedisAddr,
			Password: cfg.RedisPassword,
			DB:       cfg.RedisDB,
		}),
		prefix:    cfg.QueuePrefix,
		delayPoll: cfg.DelayPoll,
	}
}

func (r *redisFallback) listKey(topic string) string  { return r.prefix + ":fb:" + topic }
func (r *redisFallback) delayKey(topic string) string { return r.prefix + ":fb:" + topic + ":delay" }

func (r *redisFallback) Enqueue(ctx context.Context, msg contracts.RawMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return r.client.LPush(c, r.listKey(msg.Topic), data).Err()
}

func (r *redisFallback) EnqueueDelay(ctx context.Context, msg contracts.RawMessage, due time.Time) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return r.client.ZAdd(c, r.delayKey(msg.Topic), redis.Z{
		Score:  float64(due.UnixMilli()),
		Member: data,
	}).Err()
}

func (r *redisFallback) EnqueueDLQ(ctx context.Context, env contracts.DLQEnvelope) error {
	data, err := json.Marshal(env)
	if err != nil {
		return err
	}
	return r.Enqueue(ctx, contracts.RawMessage{
		ID:        id.New(),
		Topic:     env.OriginalTopic + ".dlq",
		Key:       env.Message.Key,
		RequestID: env.Message.RequestID,
		Payload:   data,
	})
}

func (r *redisFallback) startWorker(ctx context.Context, topic string, concurrency int, handle deliveryFunc) {
	if concurrency <= 0 {
		concurrency = 1
	}
	for i := 0; i < concurrency; i++ {
		go func() {
			for {
				if ctx.Err() != nil {
					return
				}
				res, err := r.client.BLPop(ctx, time.Second, r.listKey(topic)).Result()
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					continue
				}
				if len(res) != 2 {
					continue
				}
				body := []byte(res[1])
				handle(ctx, topic, body,
					func() error { return nil },
					func(requeue bool) error {
						if !requeue {
							return nil
						}
						c, cancel := context.WithTimeout(context.Background(), time.Second)
						defer cancel()
						return r.client.LPush(c, r.listKey(topic), body).Err()
					})
			}
		}()
	}
}

func (r *redisFallback) startMover(ctx context.Context, topic string) {
	go func() {
		ticker := time.NewTicker(r.delayPoll)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = r.client.Eval(ctx, moveDueLua, []string{r.delayKey(topic), r.listKey(topic)}, time.Now().UnixMilli()).Err()
			}
		}
	}()
}

func (r *redisFallback) Depths(topics []string) map[string]int {
	out := make(map[string]int, len(topics))
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	for _, t := range topics {
		n, err := r.client.LLen(ctx, r.listKey(t)).Result()
		if err != nil {
			continue
		}
		z, err := r.client.ZCard(ctx, r.delayKey(t)).Result()
		if err != nil {
			continue
		}
		out[t] = int(n + z)
	}
	return out
}

func (r *redisFallback) Close() error {
	return r.client.Close()
}
