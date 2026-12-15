package driverkit

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/zhoudm1743/go-fast-framework/contracts"
)

func TestRawSchedulerFiresInOrder(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var order []string
	s := NewRawScheduler(ctx, func(ctx context.Context, m contracts.RawMessage) error {
		mu.Lock()
		order = append(order, m.ID)
		mu.Unlock()
		return nil
	}, nil)
	go s.Run()

	s.Schedule(contracts.RawMessage{ID: "second"}, time.Now().Add(60*time.Millisecond))
	s.Schedule(contracts.RawMessage{ID: "first"}, time.Now().Add(20*time.Millisecond))

	time.Sleep(120 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(order) != 2 || order[0] != "first" || order[1] != "second" {
		t.Fatalf("order = %v", order)
	}
}

func TestPubSubRunnerLifecycle(t *testing.T) {
	r := NewPubSubRunner(3)
	var notified []string
	r.OnSubscribe = func(topic string) { notified = append(notified, topic) }

	r.Subscribe("a", func(ctx context.Context, m contracts.RawMessage) error { return nil }, contracts.WithConcurrency(2))
	if len(notified) != 1 || notified[0] != "a" {
		t.Fatalf("notified = %v", notified)
	}
	subs := r.Subscriptions()
	if len(subs["a"]) != 1 || subs["a"][0].Config.Concurrency != 2 || subs["a"][0].Config.MaxRetries != 3 {
		t.Fatalf("subs = %+v", subs)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- r.Run(ctx, func(ctx context.Context, _ map[string][]Subscription) error {
			close(started)
			<-ctx.Done()
			return nil
		})
	}()
	<-started
	if err := r.Run(ctx, nil); err == nil {
		t.Fatal("second Run must return error")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not exit on ctx cancel")
	}
}
