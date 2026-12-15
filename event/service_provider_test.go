package event

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhoudm1743/go-fast-framework/config"
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/facades"
	"github.com/zhoudm1743/go-fast-framework/foundation"
	"github.com/zhoudm1743/go-fast-framework/mock"
	goqueue "github.com/zhoudm1743/go-fast-framework/queue"
	"github.com/zhoudm1743/go-fast-framework/queue/rabbitmq_driver"
)

type shippedEvent struct{}

func (shippedEvent) Handle(args []contracts.EventArg) ([]contracts.EventArg, error) { return args, nil }

type asyncListener struct {
	done chan []any
}

func (l *asyncListener) Signature() string { return "test:async_shipment" }
func (l *asyncListener) Queue(...any) contracts.EventQueue {
	return contracts.EventQueue{Enable: true, Queue: "emails"}
}
func (l *asyncListener) Handle(args ...any) error {
	l.done <- args
	return nil
}

type poisonListener struct {
	calls int32
}

func (l *poisonListener) Signature() string { return "test:poison_listener" }
func (l *poisonListener) Queue(...any) contracts.EventQueue {
	return contracts.EventQueue{Enable: true}
}
func (l *poisonListener) Handle(...any) error {
	atomic.AddInt32(&l.calls, 1)
	return errors.New("permanent downstream error")
}

func newEventQueueApp(t *testing.T, values map[string]any) foundation.Application {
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
	app.SetProviders([]foundation.ServiceProvider{
		&goqueue.ServiceProvider{},
		&ServiceProvider{},
	})
	app.Boot()
	facades.SetApp(app)
	return app
}

func TestEventAsyncListenerUsesPersistentQueue(t *testing.T) {
	app := newEventQueueApp(t, nil)
	defer app.Shutdown()

	l := &asyncListener{done: make(chan []any, 1)}
	RegisterEvents(app, map[contracts.Eventer][]contracts.EventListener{
		shippedEvent{}: {l},
	})

	if err := facades.Event().Job(shippedEvent{}, []contracts.EventArg{{Type: "string", Value: "order-1"}}).Dispatch(); err != nil {
		t.Fatal(err)
	}
	select {
	case args := <-l.done:
		if len(args) != 1 || args[0] != "order-1" {
			t.Fatalf("args = %#v", args)
		}
	case <-time.After(time.Second):
		t.Fatal("async listener did not execute")
	}

	// 核心断言：listenerJob 已注册到共享注册表，持久化驱动可按签名重建
	rebuilt := rabbitmq_driver.GetJob("event:" + l.Signature())
	if rebuilt == nil {
		t.Fatal("listenerJob not registered in shared queue job registry")
	}
	if err := rebuilt.Handle("order-1"); err != nil {
		t.Fatalf("rebuilt listenerJob failed: %v", err)
	}
	select {
	case args := <-l.done:
		if len(args) != 1 || args[0] != "order-1" {
			t.Fatalf("rebuilt args = %#v", args)
		}
	case <-time.After(time.Second):
		t.Fatal("rebuilt listener did not execute")
	}
}

func TestEventServiceProviderRabbitMQEndToEnd(t *testing.T) {
	url := os.Getenv("RABBITMQ_URL")
	if url == "" {
		t.Skip("RABBITMQ_URL not set")
	}
	app := newEventQueueApp(t, map[string]any{
		"queue.driver":          "rabbitmq",
		"queue.rabbitmq.url":    url,
		"queue.rabbitmq.prefix": "gofast_ev_it",
		"queue.rabbitmq.queues": []string{"default", "emails"},
	})
	defer app.Shutdown()

	okListener := &asyncListener{done: make(chan []any, 1)}
	poison := &poisonListener{}
	RegisterEvents(app, map[contracts.Eventer][]contracts.EventListener{
		shippedEvent{}: {poison, okListener},
	})

	for _, id := range []string{"order-2", "order-3"} {
		if err := facades.Event().Job(shippedEvent{}, []contracts.EventArg{{Type: "string", Value: id}}).Dispatch(); err != nil {
			t.Fatal(err)
		}
	}

	got := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case args := <-okListener.done:
			got[args[0].(string)] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("listener did not run via rabbitmq, got=%v", got)
		}
	}
	if !got["order-2"] || !got["order-3"] {
		t.Fatalf("poison listener blocked subsequent events: %v", got)
	}
	if n := atomic.LoadInt32(&poison.calls); n != 2 {
		t.Fatalf("poison calls = %d, want 2 (each event attempted once)", n)
	}
}
