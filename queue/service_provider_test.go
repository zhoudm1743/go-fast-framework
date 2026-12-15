package queue

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/zhoudm1743/go-fast-framework/config"
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/foundation"
	"github.com/zhoudm1743/go-fast-framework/mock"
	"github.com/zhoudm1743/go-fast-framework/queue/kafka_driver"
	"github.com/zhoudm1743/go-fast-framework/queue/messaging"
	"github.com/zhoudm1743/go-fast-framework/queue/rabbitmq_driver"
)

func newQueueProviderApp(t *testing.T, values map[string]any) foundation.Application {
	t.Helper()
	cfg, err := config.NewConfig(filepath.Join(t.TempDir(), "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range values {
		cfg.Set(k, v)
	}

	app := foundation.NewApplication(".")
	app.Instance("config", cfg)
	app.Instance("log", mock.NewMockLog())
	app.SetProviders([]foundation.ServiceProvider{&ServiceProvider{}})
	app.Boot()
	return app
}

func TestServiceProvider_DefaultMemory(t *testing.T) {
	app := newQueueProviderApp(t, nil)
	q, err := app.Make("queue")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := q.(*manager); !ok {
		t.Fatalf("expected *manager by default, got %T", q)
	}
	app.Shutdown()
}

func TestServiceProvider_MessagingDriver(t *testing.T) {
	srv := miniredis.RunT(t)
	spillDir := t.TempDir()
	app := newQueueProviderApp(t, map[string]any{
		"queue.driver":                  "messaging",
		"queue.messaging.auto_run":      false,
		"queue.messaging.rabbitmq.url":  "amqp://guest:guest@127.0.0.1:1/",
		"queue.messaging.redis.addr":    srv.Addr(),
		"queue.messaging.spill_dir":     spillDir,
		"queue.messaging.delay_poll_ms": 30,
	})
	q, err := app.Make("queue")
	if err != nil {
		t.Fatalf("Make(queue) error: %v", err)
	}
	if _, ok := q.(*messaging.Engine); !ok {
		t.Fatalf("expected *messaging.Engine, got %T", q)
	}
	cq := q.(contracts.Queue)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan string, 1)
	cq.Subscribe("fee", func(ctx context.Context, m contracts.RawMessage) error {
		done <- m.RequestID
		return nil
	})
	go func() { _ = cq.Run(ctx) }()

	// 主通道不可达时自动降级 Redis（auto_run=false 时手动 Run 消费）
	if err := cq.Publish(ctx, contracts.RawMessage{Topic: "fee", RequestID: "sp-req", Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-done:
		if id != "sp-req" {
			t.Fatalf("got %s", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("messaging driver via ServiceProvider did not consume")
	}
	cancel()
	app.Shutdown()
}

func TestServiceProvider_DriverSelection(t *testing.T) {
	t.Run("unknown", func(t *testing.T) {
		app := newQueueProviderApp(t, map[string]any{"queue.driver": "bogus"})
		defer app.Shutdown()
		if _, err := app.Make("queue"); err == nil {
			t.Fatal("expected error for unknown driver")
		}
	})

	t.Run("kafka_missing_brokers", func(t *testing.T) {
		app := newQueueProviderApp(t, map[string]any{"queue.driver": "kafka"})
		defer app.Shutdown()
		if _, err := app.Make("queue"); err == nil {
			t.Fatal("expected error when kafka brokers missing")
		}
	})

	t.Run("kafka_unreachable", func(t *testing.T) {
		app := newQueueProviderApp(t, map[string]any{
			"queue.driver":             "kafka",
			"queue.kafka.brokers":      []string{"127.0.0.1:1"},
			"queue.kafka.dial_timeout": "200ms",
		})
		defer app.Shutdown()
		if _, err := app.Make("queue"); err == nil {
			t.Fatal("expected connection error for unreachable kafka")
		}
	})

	t.Run("rabbitmq_url_from_env", func(t *testing.T) {
		url := os.Getenv("RABBITMQ_URL")
		if url == "" {
			t.Skip("RABBITMQ_URL not set")
		}
		app := newQueueProviderApp(t, map[string]any{
			"queue.driver":       "rabbitmq",
			"queue.rabbitmq.url": url,
		})
		q, err := app.Make("queue")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := q.(*rabbitmq_driver.RabbitMQDriver); !ok {
			t.Fatalf("expected *rabbitmq_driver.RabbitMQDriver, got %T", q)
		}
		app.Shutdown()
	})

	t.Run("contracts_check", func(t *testing.T) {
		var _ contracts.Queue = (*kafka_driver.KafkaDriver)(nil)
		var _ contracts.Queue = (*rabbitmq_driver.RabbitMQDriver)(nil)
	})
}
