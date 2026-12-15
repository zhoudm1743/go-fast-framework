package driverkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhoudm1743/go-fast-framework/contracts"
)

// RunPubSubConformance 校验任意 contracts.Queue 实现的消息模式基本语义。
func RunPubSubConformance(t *testing.T, newQueue func(t *testing.T) contracts.Queue) {
	t.Helper()

	t.Run("PublishSubscribeAndDelay", func(t *testing.T) {
		q := newQueue(t)
		defer func() { _ = q.Close(context.Background()) }()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		runDone := make(chan error, 1)

		var mu sync.Mutex
		got := map[string]contracts.RawMessage{}
		var delayedAt time.Time
		start := time.Now()

		q.Subscribe("orders", func(ctx context.Context, m contracts.RawMessage) error {
			mu.Lock()
			defer mu.Unlock()
			if m.Type == "delayed" {
				delayedAt = time.Now()
			}
			got[m.ID] = m
			return nil
		}, contracts.WithConcurrency(2))

		go func() { runDone <- q.Run(ctx) }()
		time.Sleep(30 * time.Millisecond)

		for i := 0; i < 10; i++ {
			err := q.Publish(ctx, contracts.RawMessage{
				RequestID: fmt.Sprintf("req-%d", i),
				Topic:     "orders",
				Key:       fmt.Sprintf("order-%d", i),
				Type:      "created",
				Payload:   []byte(fmt.Sprintf(`{"i":%d}`, i)),
			})
			if err != nil {
				t.Fatalf("Publish: %v", err)
			}
		}
		if err := q.Publish(ctx, contracts.RawMessage{
			Topic:   "orders",
			Type:    "delayed",
			Payload: []byte(`{"d":1}`),
			Delay:   120 * time.Millisecond,
		}); err != nil {
			t.Fatalf("Publish delayed: %v", err)
		}

		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			n := len(got)
			dAt := delayedAt
			mu.Unlock()
			if n == 11 {
				if dAt.Sub(start) < 100*time.Millisecond {
					t.Fatalf("delayed message fired too early: %v", dAt.Sub(start))
				}
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		mu.Lock()
		if len(got) != 11 {
			t.Fatalf("received %d/11 messages", len(got))
		}
		mu.Unlock()

		cancel()
		select {
		case <-runDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not stop after ctx cancel")
		}
	})

	t.Run("RetryAndDLQ", func(t *testing.T) {
		q := newQueue(t)
		defer func() { _ = q.Close(context.Background()) }()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var flakyCalls int32
		flakyDone := make(chan struct{})
		dlqCh := make(chan contracts.DLQEnvelope, 1)

		q.Subscribe("fee", func(ctx context.Context, m contracts.RawMessage) error {
			n := atomic.AddInt32(&flakyCalls, 1)
			if m.Key == "poison" {
				return errors.New("permanent failure")
			}
			if n < 3 {
				return errors.New("temporary failure")
			}
			close(flakyDone)
			return nil
		}, contracts.WithMaxRetries(2))

		q.Subscribe("fee.dlq", func(ctx context.Context, m contracts.RawMessage) error {
			var env contracts.DLQEnvelope
			if err := json.Unmarshal(m.Payload, &env); err != nil {
				return err
			}
			dlqCh <- env
			return nil
		})

		go func() { _ = q.Run(ctx) }()
		time.Sleep(30 * time.Millisecond)

		if err := q.Publish(ctx, contracts.RawMessage{Topic: "fee", Key: "flaky", Payload: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
		if err := q.Publish(ctx, contracts.RawMessage{Topic: "fee", Key: "poison", Payload: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}

		select {
		case <-flakyDone:
			if atomic.LoadInt32(&flakyCalls) < 3 {
				t.Fatalf("flaky calls = %d", flakyCalls)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("flaky message did not succeed after retries")
		}

		select {
		case env := <-dlqCh:
			if env.OriginalTopic != "fee" || env.Message.Key != "poison" || env.Attempt != 2 {
				t.Fatalf("unexpected DLQ envelope: %+v", env)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("poison message did not reach DLQ")
		}
	})
}
