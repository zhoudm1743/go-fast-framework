package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/mock"
)

// ── 可控主通道测试替身 ────────────────────────────────────────────────

type fakePrimary struct {
	up        atomic.Bool
	published []contracts.RawMessage
	mu        sync.Mutex
	deliver   deliveryFunc
}

func (f *fakePrimary) Publish(ctx context.Context, m contracts.RawMessage) error {
	if !f.up.Load() {
		return errors.New("primary down")
	}
	f.mu.Lock()
	f.published = append(f.published, m)
	deliver := f.deliver
	f.mu.Unlock()
	if deliver != nil {
		data, err := json.Marshal(m)
		if err != nil {
			return err
		}
		go deliver(ctx, m.Topic, data, func() error { return nil }, func(bool) error { return nil })
	}
	return nil
}

func (f *fakePrimary) EnsureTopic(topic string) {}
func (f *fakePrimary) Up() bool                 { return f.up.Load() }

func (f *fakePrimary) Run(ctx context.Context, deliver deliveryFunc) error {
	f.mu.Lock()
	f.deliver = deliver
	f.mu.Unlock()
	<-ctx.Done()
	return nil
}

func (f *fakePrimary) Close() error { f.up.Store(false); return nil }

func (f *fakePrimary) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.published)
}

func testConfig(t *testing.T, redisAddr string) Config {
	return Config{
		QueuePrefix:     "hycharge",
		RabbitMQURL:     "amqp://fake",
		Exchange:        "hycharge.exchange",
		RedisAddr:       redisAddr,
		SpillDir:        t.TempDir(),
		DelayPoll:       30 * time.Millisecond,
		ReconnectDelay:  50 * time.Millisecond,
		PublishTimeout:  200 * time.Millisecond,
		MaxRetries:      2,
		RetryBaseDelay:  40 * time.Millisecond,
		ShutdownTimeout: 2 * time.Second,
	}
}

func TestPublishFallbackAndRecovery(t *testing.T) {
	srv := miniredis.RunT(t)
	fp := &fakePrimary{}
	cfg := testConfig(t, srv.Addr())
	e, err := newWithTransports(mock.NewMockLog(), cfg, fp, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var consumed int32
	done := make(chan string, 4)
	e.Subscribe("fee", func(ctx context.Context, m contracts.RawMessage) error {
		atomic.AddInt32(&consumed, 1)
		done <- m.RequestID
		return nil
	})
	go func() { _ = e.Run(ctx) }()
	time.Sleep(30 * time.Millisecond)

	// 1. 主通道挂 → 落 Redis 兜底并被消费
	if err := e.Publish(ctx, contracts.RawMessage{Topic: "fee", Key: "o1", RequestID: "r-fb", Payload: []byte(`{"p":1}`)}); err != nil {
		t.Fatalf("fallback publish failed: %v", err)
	}
	select {
	case id := <-done:
		if id != "r-fb" {
			t.Fatalf("got %s", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fallback message not consumed")
	}

	// 2. 主/Redis 双挂 → 落磁盘 spill
	srv.Close()
	if err := e.Publish(ctx, contracts.RawMessage{Topic: "fee", Key: "o2", RequestID: "r-spill", Payload: []byte(`{"p":2}`)}); err != nil {
		t.Fatalf("spill publish failed: %v", err)
	}
	if e.Stats().SpillDepth != 1 {
		t.Fatalf("spill depth = %d, want 1", e.Stats().SpillDepth)
	}

	// 3. Redis 恢复 → spill 自动回补并被消费、文件删除
	srv2 := miniredis.NewMiniRedis()
	if err := srv2.StartAddr(cfg.RedisAddr); err != nil {
		t.Fatal(err)
	}
	defer srv2.Close()

	select {
	case id := <-done:
		if id != "r-spill" {
			t.Fatalf("got %s", id)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("spilled message not replayed after redis recovery")
	}
	deadline := time.Now().Add(2 * time.Second)
	for e.Stats().SpillDepth != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if e.Stats().SpillDepth != 0 {
		t.Fatal("spill file not cleaned after replay")
	}

	// 4. 主通道恢复 → 回到主通道发布
	fp.up.Store(true)
	if err := e.Publish(ctx, contracts.RawMessage{Topic: "fee", Key: "o3", RequestID: "r-pri", Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if fp.count() != 1 {
		t.Fatalf("primary published = %d, want 1", fp.count())
	}
}

func TestDelayedDeduperRetryAndDLQ(t *testing.T) {
	srv := miniredis.RunT(t)
	fp := &fakePrimary{}
	fp.up.Store(true)
	cfg := testConfig(t, srv.Addr())
	e, err := newWithTransports(mock.NewMockLog(), cfg, fp, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var handlerCalls int32
	var dlqEnv contracts.DLQEnvelope
	dlqDone := make(chan struct{})
	start := time.Now()

	e.Subscribe("settle", func(ctx context.Context, m contracts.RawMessage) error {
		atomic.AddInt32(&handlerCalls, 1)
		if m.Key == "dedup-me" {
			t.Error("deduped message must not reach handler")
		}
		if m.Key == "poison" {
			return errors.New("balance mismatch")
		}
		return nil
	}, contracts.WithDeduper(func(ctx context.Context, m contracts.RawMessage) (bool, error) {
		return m.Key == "dedup-me", nil
	}))

	e.Subscribe("settle.dlq", func(ctx context.Context, m contracts.RawMessage) error {
		if err := json.Unmarshal(m.Payload, &dlqEnv); err != nil {
			return err
		}
		close(dlqDone)
		return nil
	})

	go func() { _ = e.Run(ctx) }()
	time.Sleep(30 * time.Millisecond)

	// 延时消息（即使主通道正常，也必须走 Redis ZSET）
	if err := e.Publish(ctx, contracts.RawMessage{Topic: "settle", Key: "delayed-1", RequestID: "r-d", Payload: []byte(`{}`), Delay: 150 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	// 幂等跳过
	if err := e.Publish(ctx, contracts.RawMessage{Topic: "settle", Key: "dedup-me", RequestID: "r-skip", Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	// 重试耗尽进 DLQ
	if err := e.Publish(ctx, contracts.RawMessage{Topic: "settle", Key: "poison", RequestID: "r-poison", Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-dlqDone:
	case <-time.After(5 * time.Second):
		t.Fatal("DLQ not received")
	}
	if dlqEnv.OriginalTopic != "settle" || dlqEnv.Message.RequestID != "r-poison" || dlqEnv.Attempt != 2 || dlqEnv.Error != "balance mismatch" {
		t.Fatalf("unexpected DLQ envelope: %+v", dlqEnv)
	}
	if time.Since(start) < 150*time.Millisecond {
		t.Fatal("test finished before delayed message due")
	}
	if n := atomic.LoadInt32(&handlerCalls); n != 4 { // 1 delayed + 3 poison attempts
		t.Fatalf("handler calls = %d, want 4", n)
	}
	st := e.Stats()
	if st.DedupSkipped != 1 || st.DLQed != 1 || st.Retried != 2 || !st.PrimaryUp {
		t.Fatalf("unexpected stats: %+v", st)
	}
	_ = fmt.Sprint()
}
