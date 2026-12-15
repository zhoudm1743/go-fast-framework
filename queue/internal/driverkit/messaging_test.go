package driverkit

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/mock"
)

func TestApplySubOptionsDefaults(t *testing.T) {
	cfg := ApplySubOptions(3, nil)
	if cfg.Concurrency != 1 || cfg.MaxRetries != 3 {
		t.Fatalf("defaults = %+v", cfg)
	}
	cfg = ApplySubOptions(3, []contracts.SubOption{contracts.WithConcurrency(4), contracts.WithMaxRetries(0)})
	if cfg.Concurrency != 4 || cfg.MaxRetries != 0 {
		t.Fatalf("overrides = %+v", cfg)
	}
}

func TestBackoff(t *testing.T) {
	if Backoff(time.Second, 1) != time.Second ||
		Backoff(time.Second, 2) != 2*time.Second ||
		Backoff(time.Second, 3) != 4*time.Second {
		t.Fatal("unexpected backoff progression")
	}
	if Backoff(time.Second, 100) > time.Hour {
		t.Fatal("backoff must be capped")
	}
}

func TestMessageExecutorSuccessAndDedup(t *testing.T) {
	st := &MessageStatsCounter{}
	exec := &MessageExecutor{
		Topic:  "fee",
		Config: ApplySubOptions(3, nil),
		Stats:  st,
	}
	called := false
	if act := exec.Process(context.Background(), contracts.RawMessage{Topic: "fee"}, func(ctx context.Context, m contracts.RawMessage) error {
		called = true
		return nil
	}); act != ActionAck || !called || st.Consumed.Load() != 1 {
		t.Fatalf("success path failed: called=%v consumed=%d", called, st.Consumed.Load())
	}

	exec.Config.Deduper = func(ctx context.Context, m contracts.RawMessage) (bool, error) { return true, nil }
	called = false
	if act := exec.Process(context.Background(), contracts.RawMessage{Topic: "fee"}, func(ctx context.Context, m contracts.RawMessage) error {
		called = true
		return nil
	}); act != ActionAck || called || st.DedupSkipped.Load() != 1 {
		t.Fatalf("dedup skip failed: called=%v skipped=%d", called, st.DedupSkipped.Load())
	}
}

func TestMessageExecutorRetryAndDLQ(t *testing.T) {
	st := &MessageStatsCounter{}
	var scheduled []time.Duration
	var dlqEnv contracts.DLQEnvelope

	exec := &MessageExecutor{
		Topic:     "fee",
		Config:    ApplySubOptions(2, nil),
		Stats:     st,
		BaseDelay: time.Second,
		Log:       mock.NewMockLog(),
		ScheduleRetry: func(ctx context.Context, m contracts.RawMessage, d time.Duration) error {
			if m.Attempt != len(scheduled)+1 {
				t.Errorf("attempt = %d", m.Attempt)
			}
			scheduled = append(scheduled, d)
			return nil
		},
		WriteDLQ: func(ctx context.Context, env contracts.DLQEnvelope) error {
			dlqEnv = env
			return nil
		},
	}
	boom := errors.New("settlement timeout")
	h := func(ctx context.Context, m contracts.RawMessage) error { return boom }

	// Attempt 0 -> retry 1 (1s)
	if act := exec.Process(context.Background(), contracts.RawMessage{Topic: "fee", Attempt: 0}, h); act != ActionAck {
		t.Fatal("expected ack after scheduling retry")
	}
	// Attempt 1 -> retry 2 (2s)
	_ = exec.Process(context.Background(), contracts.RawMessage{Topic: "fee", Attempt: 1}, h)
	// Attempt 2 -> exhausted -> DLQ
	if act := exec.Process(context.Background(), contracts.RawMessage{Topic: "fee", Attempt: 2, RequestID: "req-9"}, h); act != ActionAck {
		t.Fatal("expected ack after DLQ")
	}

	if len(scheduled) != 2 || scheduled[0] != time.Second || scheduled[1] != 2*time.Second {
		t.Fatalf("scheduled = %v", scheduled)
	}
	if dlqEnv.OriginalTopic != "fee" || dlqEnv.Error != boom.Error() || dlqEnv.Attempt != 2 || dlqEnv.Message.RequestID != "req-9" {
		t.Fatalf("dlq env = %+v", dlqEnv)
	}
	if st.Retried.Load() != 2 || st.DLQed.Load() != 1 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestMessageExecutorPanicAndFailureFallback(t *testing.T) {
	st := &MessageStatsCounter{}
	exec := &MessageExecutor{
		Topic:  "fee",
		Config: ApplySubOptions(1, nil),
		Stats:  st,
		Log:    mock.NewMockLog(),
		ScheduleRetry: func(ctx context.Context, m contracts.RawMessage, d time.Duration) error {
			return errors.New("redis down")
		},
	}
	if act := exec.Process(context.Background(), contracts.RawMessage{Topic: "fee"}, func(ctx context.Context, m contracts.RawMessage) error {
		panic("nil pointer")
	}); act != ActionNack {
		t.Fatal("expected Nack when retry scheduling fails on panic")
	}

	exec.Config.MaxRetries = 0
	exec.WriteDLQ = func(ctx context.Context, env contracts.DLQEnvelope) error { return errors.New("all dlq down") }
	if act := exec.Process(context.Background(), contracts.RawMessage{Topic: "fee"}, func(ctx context.Context, m contracts.RawMessage) error {
		return errors.New("fail")
	}); act != ActionNack {
		t.Fatal("expected Nack when DLQ write fails")
	}
}
