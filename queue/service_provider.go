package queue

import (
	"context"
	"fmt"
	"time"

	"github.com/zhoudm1743/go-fast-framework/foundation"
	"github.com/zhoudm1743/go-fast-framework/queue/kafka_driver"
	"github.com/zhoudm1743/go-fast-framework/queue/messaging"
	"github.com/zhoudm1743/go-fast-framework/queue/rabbitmq_driver"
	"github.com/zhoudm1743/go-fast-framework/queue/redis_driver"
)

// ServiceProvider 队列服务提供者。
//
// 注册 "queue" 单例（contracts.Queue），按 queue.driver 选择驱动：
//   - memory（默认）：进程内有界 worker 池
//   - redis：queue/redis.{host,port,password,db,prefix}
//   - kafka：queue.kafka.{brokers,topic,queues,group_id,username,password,dial_timeout}
//   - rabbitmq：queue.rabbitmq.{url,prefix,queues,prefetch,dial_timeout}
type ServiceProvider struct{}

func (sp *ServiceProvider) Register(app foundation.Application) {
	app.Singleton("queue", func(app foundation.Application) (any, error) {
		cfg := app.Config()
		log := app.Log()

		switch driver := cfg.GetString("queue.driver", "memory"); driver {
		case "memory":
			var opts []Option
			if n := cfg.GetInt("queue.workers", 0); n > 0 {
				opts = append(opts, WithWorkers(n))
			}
			return New(log, opts...), nil
		case "redis":
			return redis_driver.New(log, redis_driver.Config{
				Host:     cfg.GetString("queue.redis.host", "127.0.0.1"),
				Port:     cfg.GetInt("queue.redis.port", 6379),
				Password: cfg.GetString("queue.redis.password", ""),
				DB:       cfg.GetInt("queue.redis.db", 0),
				Prefix:   cfg.GetString("queue.redis.prefix", "gofast"),
				Workers:  cfg.GetInt("queue.workers", 0),
			})
		case "kafka":
			return kafka_driver.New(log, kafka_driver.Config{
				Brokers:     cfg.GetStringSlice("queue.kafka.brokers"),
				Topic:       cfg.GetString("queue.kafka.topic", "gofast-queue"),
				Queues:      cfg.GetStringSlice("queue.kafka.queues"),
				GroupID:     cfg.GetString("queue.kafka.group_id", "gofast-queue"),
				Workers:     cfg.GetInt("queue.workers", 0),
				Username:    cfg.GetString("queue.kafka.username", ""),
				Password:    cfg.GetString("queue.kafka.password", ""),
				DialTimeout: parseDuration(cfg.GetString("queue.kafka.dial_timeout", "5s"), 5*time.Second),
			})
		case "rabbitmq":
			return rabbitmq_driver.New(log, rabbitmq_driver.Config{
				URL:         cfg.GetString("queue.rabbitmq.url", ""),
				Prefix:      cfg.GetString("queue.rabbitmq.prefix", "gofast"),
				Queues:      cfg.GetStringSlice("queue.rabbitmq.queues"),
				Workers:     cfg.GetInt("queue.workers", 0),
				Prefetch:    cfg.GetInt("queue.rabbitmq.prefetch", 0),
				DialTimeout: parseDuration(cfg.GetString("queue.rabbitmq.dial_timeout", "5s"), 5*time.Second),
			})
		case "messaging":
			return messaging.New(log, messaging.Config{
				QueuePrefix:     cfg.GetString("queue.messaging.queue_prefix", "hycharge"),
				RabbitMQURL:     cfg.GetString("queue.messaging.rabbitmq.url", ""),
				Exchange:        cfg.GetString("queue.messaging.rabbitmq.exchange", "hycharge.exchange"),
				ReconnectDelay:  parseDuration(cfg.GetString("queue.messaging.rabbitmq.reconnect_delay", "3s"), 3*time.Second),
				PublishTimeout:  parseDuration(cfg.GetString("queue.messaging.rabbitmq.publish_timeout", "2s"), 2*time.Second),
				RedisAddr:       cfg.GetString("queue.messaging.redis.addr", "127.0.0.1:6379"),
				RedisPassword:   cfg.GetString("queue.messaging.redis.password", ""),
				RedisDB:         cfg.GetInt("queue.messaging.redis.db", 0),
				SpillDir:        cfg.GetString("queue.messaging.spill_dir", "storage/spill/messaging"),
				DelayPoll:       time.Duration(cfg.GetInt("queue.messaging.delay_poll_ms", 200)) * time.Millisecond,
				MaxRetries:      cfg.GetInt("queue.messaging.retry.max_attempts", 3),
				RetryBaseDelay:  parseDuration(cfg.GetString("queue.messaging.retry.base_delay", "1s"), time.Second),
				ShutdownTimeout: parseDuration(cfg.GetString("queue.messaging.shutdown_timeout", "10s"), 10*time.Second),
			})
		default:
			return nil, fmt.Errorf("[GoFast] queue: 未知驱动 %q（可选 memory / redis / kafka / rabbitmq / messaging）", driver)
		}
	})
}

func (sp *ServiceProvider) Boot(app foundation.Application) error {
	var runCancel context.CancelFunc
	if app.Config().GetString("queue.driver", "memory") == "messaging" &&
		app.Config().GetBool("queue.messaging.auto_run", true) {
		q, err := app.Make("queue")
		if err != nil {
			return err
		}
		if r, ok := q.(interface{ Run(context.Context) error }); ok {
			var runCtx context.Context
			runCtx, runCancel = context.WithCancel(context.Background())
			go func() { _ = r.Run(runCtx) }()
		}
	}

	app.OnShutdown(func() {
		if runCancel != nil {
			runCancel()
		}
		if q, err := app.Make("queue"); err == nil {
			switch s := q.(type) {
			case interface{ Close(context.Context) error }:
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_ = s.Close(ctx)
			case interface{ Stop() }:
				s.Stop()
			}
		}
	})
	return nil
}

// ConfigDefaults 声明 queue 的默认配置。
func (sp *ServiceProvider) ConfigDefaults() map[string]any {
	return map[string]any{
		"queue.driver": "memory",
	}
}

func parseDuration(s string, fallback time.Duration) time.Duration {
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	return fallback
}
