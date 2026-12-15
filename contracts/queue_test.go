package contracts

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestRawMessageJSONRoundTrip(t *testing.T) {
	msg := RawMessage{
		ID:        "01abc",
		RequestID: "req-001",
		Topic:     "fee.channel",
		Key:       "order-123",
		Type:      "P3",
		Payload:   []byte(`{"amount":12.5}`),
		Delay:     12 * time.Hour,
		Attempt:   2,
	}
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	var got RawMessage
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != msg.ID || got.RequestID != msg.RequestID || got.Topic != msg.Topic ||
		got.Key != msg.Key || got.Type != msg.Type || string(got.Payload) != string(msg.Payload) ||
		got.Delay != msg.Delay || got.Attempt != msg.Attempt {
		t.Fatalf("roundtrip mismatch: got %+v, want %+v", got, msg)
	}
}

func TestSubscribeOptions(t *testing.T) {
	var cfg SubscribeConfig
	WithConcurrency(4)(&cfg)
	WithMaxRetries(5)(&cfg)
	called := false
	WithDeduper(func(ctx context.Context, msg RawMessage) (bool, error) {
		called = true
		return true, nil
	})(&cfg)

	if cfg.Concurrency != 4 || cfg.MaxRetries != 5 || cfg.Deduper == nil {
		t.Fatalf("unexpected subscribe config: %+v", cfg)
	}
	skip, err := cfg.Deduper(context.Background(), RawMessage{})
	if err != nil || !skip || !called {
		t.Fatalf("deduper not wired: skip=%v err=%v called=%v", skip, err, called)
	}
}
