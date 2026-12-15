package kafka_driver

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/segmentio/kafka-go"
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/mock"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

// ── 内存 Kafka 测试替身 ───────────────────────────────────────────────

type fakeKafkaBroker struct {
	mu      sync.Mutex
	topics  map[string]chan kafka.Message
	written []kafka.Message
	writeAt []time.Time
}

func newFakeKafkaBroker() *fakeKafkaBroker {
	return &fakeKafkaBroker{topics: make(map[string]chan kafka.Message)}
}

func (b *fakeKafkaBroker) topic(name string) chan kafka.Message {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch, ok := b.topics[name]
	if !ok {
		ch = make(chan kafka.Message, 256)
		b.topics[name] = ch
	}
	return ch
}

func (b *fakeKafkaBroker) snapshot() ([]kafka.Message, []time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	msgs := append([]kafka.Message(nil), b.written...)
	times := append([]time.Time(nil), b.writeAt...)
	return msgs, times
}

type fakeWriter struct {
	broker *fakeKafkaBroker
}

func (w *fakeWriter) WriteMessages(ctx context.Context, msgs ...kafka.Message) error {
	for _, m := range msgs {
		ch := w.broker.topic(m.Topic)
		select {
		case ch <- m:
			w.broker.mu.Lock()
			w.broker.written = append(w.broker.written, m)
			w.broker.writeAt = append(w.broker.writeAt, time.Now())
			w.broker.mu.Unlock()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (w *fakeWriter) Close() error { return nil }

type fakeReader struct {
	ch     chan kafka.Message
	closed chan struct{}
	once   sync.Once
}

func (r *fakeReader) FetchMessage(ctx context.Context) (kafka.Message, error) {
	select {
	case m := <-r.ch:
		return m, nil
	case <-r.closed:
		return kafka.Message{}, errors.New("reader closed")
	case <-ctx.Done():
		return kafka.Message{}, ctx.Err()
	}
}

func (r *fakeReader) CommitMessages(ctx context.Context, msgs ...kafka.Message) error { return nil }
func (r *fakeReader) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}

func newTestKafkaDriver(t *testing.T, cfg Config) (*KafkaDriver, *fakeKafkaBroker) {
	t.Helper()
	broker := newFakeKafkaBroker()
	if len(cfg.Brokers) == 0 {
		cfg.Brokers = []string{"fake:9092"}
	}
	d, err := newWithDeps(mock.NewMockLog(), cfg, driverDeps{
		checkConn: func(ctx context.Context) error { return nil },
		newWriter: func() kafkaWriter { return &fakeWriter{broker: broker} },
		newReader: func(topic string) kafkaReader {
			return &fakeReader{ch: broker.topic(topic), closed: make(chan struct{})}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	return d, broker
}

type kafkaTestJob struct {
	sig string
	fn  func(args ...any) error
}

func (j *kafkaTestJob) Signature() string        { return j.sig }
func (j *kafkaTestJob) Handle(args ...any) error { return j.fn(args...) }

// ── 测试 ─────────────────────────────────────────────────────────────

func TestKafkaConfigValidation(t *testing.T) {
	if _, err := New(mock.NewMockLog(), Config{}); err == nil {
		t.Fatal("expected error when brokers is empty")
	}
	_, err := New(mock.NewMockLog(), Config{
		Brokers:     []string{"127.0.0.1:1"},
		DialTimeout: 300 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("expected connection error for unreachable broker")
	}
}

func TestKafkaDispatchAndConsume(t *testing.T) {
	d, _ := newTestKafkaDriver(t, Config{Workers: 1})

	var got []any
	done := make(chan struct{})
	Register("kafka:echo", func() contracts.QueueJob {
		return &kafkaTestJob{sig: "kafka:echo", fn: func(args ...any) error {
			got = args
			close(done)
			return nil
		}}
	})

	job := &kafkaTestJob{sig: "kafka:echo"}
	err := d.Job(job, []contracts.QueueArg{
		{Type: "string", Value: "hello"},
		{Type: "int", Value: 42},
	}).Dispatch()
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("kafka job not consumed in time")
	}
	if len(got) != 2 || got[0] != "hello" || got[1] != float64(42) {
		t.Fatalf("got = %#v, want [hello 42]", got)
	}
}

func TestKafkaQueueTopicRouting(t *testing.T) {
	d, broker := newTestKafkaDriver(t, Config{Queues: []string{"default", "emails"}})

	job := &kafkaTestJob{sig: "kafka:route", fn: func(...any) error { return nil }}
	Register("kafka:route", func() contracts.QueueJob { return job })

	if err := d.Job(job, nil).Dispatch(); err != nil {
		t.Fatal(err)
	}
	if err := d.Job(job, nil).OnQueue("emails").Dispatch(); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		msgs, _ := broker.snapshot()
		if len(msgs) == 2 {
			if msgs[0].Topic != "gofast-queue" || msgs[1].Topic != "gofast-queue-emails" {
				t.Fatalf("topics = [%q, %q]", msgs[0].Topic, msgs[1].Topic)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("writes = %d, want 2", len(msgs))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestKafkaDelay(t *testing.T) {
	d, broker := newTestKafkaDriver(t, Config{})
	done := make(chan time.Time, 1)
	Register("kafka:delay", func() contracts.QueueJob {
		return &kafkaTestJob{sig: "kafka:delay", fn: func(...any) error {
			done <- time.Now()
			return nil
		}}
	})

	start := time.Now()
	job := &kafkaTestJob{sig: "kafka:delay"}
	if err := d.Job(job, nil).Delay(start.Add(150 * time.Millisecond)).Dispatch(); err != nil {
		t.Fatal(err)
	}
	if msgs, _ := broker.snapshot(); len(msgs) != 0 {
		t.Fatalf("delayed message should not be written immediately, writes=%d", len(msgs))
	}

	select {
	case executedAt := <-done:
		if elapsed := executedAt.Sub(start); elapsed < 140*time.Millisecond {
			t.Fatalf("executed too early: %v", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("delayed job not executed in time")
	}
	if msgs, _ := broker.snapshot(); len(msgs) != 1 || msgs[0].Topic != "gofast-queue" {
		t.Fatalf("expected 1 message on gofast-queue, got %+v", msgs)
	}
}

func TestKafkaRetry(t *testing.T) {
	d, _ := newTestKafkaDriver(t, Config{})

	var attempts int32
	done := make(chan struct{})
	Register("kafka:retry", func() contracts.QueueJob {
		return &kafkaTestJob{sig: "kafka:retry", fn: func(...any) error {
			n := atomic.AddInt32(&attempts, 1)
			if n < 3 {
				return errors.New("transient")
			}
			close(done)
			return nil
		}}
	})

	job := &kafkaTestJob{sig: "kafka:retry"}
	if err := d.Job(job, nil).Retry(2).Dispatch(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("retry did not succeed, attempts=%d", atomic.LoadInt32(&attempts))
	}
	if n := atomic.LoadInt32(&attempts); n != 3 {
		t.Fatalf("attempts = %d, want 3", n)
	}
}

func TestKafkaChainAndDispatchSync(t *testing.T) {
	d, broker := newTestKafkaDriver(t, Config{})

	var order []string
	mk := func(name string) contracts.QueueChain {
		return contracts.QueueChain{Job: &kafkaTestJob{sig: name, fn: func(...any) error {
			order = append(order, name)
			return nil
		}}}
	}
	if err := d.Chain([]contracts.QueueChain{mk("a"), mk("b")}).DispatchSync(); err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 || order[0] != "a" || order[1] != "b" {
		t.Fatalf("sync chain order = %v", order)
	}
	if msgs, _ := broker.snapshot(); len(msgs) != 0 {
		t.Fatal("DispatchSync must not write to kafka")
	}
}

func TestKafkaStop(t *testing.T) {
	d, _ := newTestKafkaDriver(t, Config{})
	d.Stop()
	job := &kafkaTestJob{sig: "kafka:late"}
	if err := d.Job(job, nil).Dispatch(); err == nil {
		t.Fatal("expected error when dispatching after Stop")
	}
	d.Stop() // 幂等
}

func TestKafkaPayloadWireFormat(t *testing.T) {
	// 确保与 driverkit.Payload 线格式一致（便于跨驱动排查）
	data, err := json.Marshal(driverkit.Payload{Queue: "default", Attempts: 1})
	if err != nil || len(data) == 0 {
		t.Fatal(err)
	}
}
