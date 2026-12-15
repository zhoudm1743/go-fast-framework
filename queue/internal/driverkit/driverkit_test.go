package driverkit

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zhoudm1743/go-fast-framework/contracts"
)

type kitJob struct {
	sig string
	fn  func(args ...any) error
}

func (j *kitJob) Signature() string        { return j.sig }
func (j *kitJob) Handle(args ...any) error { return j.fn(args...) }

func TestRegistryAndResolve(t *testing.T) {
	if GetJob("kit:missing") != nil {
		t.Fatal("expected nil for unregistered signature")
	}
	Register("", nil)
	if GetJob("") != nil {
		t.Fatal("expected empty signature ignored")
	}

	Register("kit:echo", func() contracts.QueueJob {
		return &kitJob{sig: "kit:echo", fn: func(args ...any) error {
			if len(args) != 2 || args[0] != "a" || args[1] != float64(7) {
				t.Errorf("unexpected args: %#v", args)
			}
			return nil
		}}
	})

	raw, err := MarshalJob(&kitJob{sig: "kit:echo"}, []contracts.QueueArg{
		{Type: "string", Value: "a"},
		{Type: "int", Value: 7},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 模拟 JSON 网络往返（int → float64）
	var roundTrip json.RawMessage
	blob, _ := json.Marshal(raw)
	_ = json.Unmarshal(blob, &roundTrip)

	rj, err := ResolveJob(roundTrip)
	if err != nil {
		t.Fatal(err)
	}
	if err := rj.Handle("kafka"); err != nil {
		t.Fatalf("Handle failed: %v", err)
	}

	missing, err := ResolveJob(json.RawMessage(`{"signature":"kit:nope","args":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := missing.Handle("rabbitmq"); err == nil || !strings.Contains(err.Error(), "[GoFast] rabbitmq queue") {
		t.Fatalf("expected driver-prefixed unregistered error, got %v", err)
	}
}

func TestPayloadJSONFieldCompatibility(t *testing.T) {
	p := Payload{
		Signatures: []string{"s1"},
		Jobs:       []json.RawMessage{json.RawMessage(`{"signature":"s1","args":[]}`)},
		Queue:      "default",
		Retry:      2,
		Attempts:   1,
		CreatedAt:  1700000000,
	}
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]any
	_ = json.Unmarshal(data, &keys)
	for _, k := range []string{"signatures", "jobs", "queue", "retry", "attempts", "created_at"} {
		if _, ok := keys[k]; !ok {
			t.Fatalf("missing wire key %q in %s", k, data)
		}
	}
}

func TestExecChainStopsOnError(t *testing.T) {
	var order []string
	mk := func(name string, fail bool) contracts.QueueChain {
		return contracts.QueueChain{Job: &kitJob{sig: name, fn: func(...any) error {
			order = append(order, name)
			if fail {
				return errors.New("boom")
			}
			return nil
		}}}
	}
	err := ExecChain([]contracts.QueueChain{mk("a", false), mk("b", true), mk("c", false)}, "kafka")
	if err == nil || !strings.Contains(err.Error(), "[GoFast] kafka queue job b failed") {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(order, []string{"a", "b"}) {
		t.Fatalf("order = %v", order)
	}
}

type captureEnqueuer struct {
	p *Pending
}

func (c *captureEnqueuer) Enqueue(p *Pending) error {
	c.p = p
	return nil
}

func TestPendingBuilder(t *testing.T) {
	ce := &captureEnqueuer{}
	delay := time.Now().Add(time.Minute)
	called := false
	job := &kitJob{sig: "kit:p", fn: func(...any) error { called = true; return nil }}

	p := NewPending(ce, "default", "kafka", []contracts.QueueChain{{Job: job}}).
		OnQueue("emails").
		OnConnection("conn2").
		Delay(delay).
		Retry(3)

	if err := p.DispatchSync(); err != nil {
		t.Fatal(err)
	}
	if !called || ce.p != nil {
		t.Fatal("DispatchSync must run inline without enqueue")
	}

	called = false
	if err := p.Dispatch(); err != nil {
		t.Fatal(err)
	}
	if called || ce.p == nil {
		t.Fatal("Dispatch must enqueue without running inline")
	}
	if ce.p.GetQueue() != "emails" || ce.p.GetConnection() != "conn2" || !ce.p.GetDelay().Equal(delay) || ce.p.GetRetry() != 3 {
		t.Fatalf("unexpected pending fields: queue=%q conn=%q delay=%v retry=%d",
			ce.p.GetQueue(), ce.p.GetConnection(), ce.p.GetDelay(), ce.p.GetRetry())
	}

	ce2 := &captureEnqueuer{}
	p2 := NewPending(ce2, "default", "kafka", nil)
	_ = p2.Dispatch()
	if ce2.p.GetQueue() != "default" {
		t.Fatalf("expected default queue, got %q", ce2.p.GetQueue())
	}
}
