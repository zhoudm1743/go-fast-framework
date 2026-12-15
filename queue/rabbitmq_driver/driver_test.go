package rabbitmq_driver

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rabbitmq/amqp091-go"
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/mock"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

// ── 内存 AMQP 测试替身 ────────────────────────────────────────────────

type fakeAmqpBroker struct {
	mu        sync.Mutex
	queues    map[string]chan amqp091.Delivery
	declared  map[string]bool
	published []publishedMsg
}

type publishedMsg struct {
	exchange string
	key      string
	msg      amqp091.Publishing
}

func newFakeAmqpBroker() *fakeAmqpBroker {
	return &fakeAmqpBroker{
		queues:   make(map[string]chan amqp091.Delivery),
		declared: make(map[string]bool),
	}
}

func (b *fakeAmqpBroker) queue(name string) chan amqp091.Delivery {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch, ok := b.queues[name]
	if !ok {
		ch = make(chan amqp091.Delivery, 256)
		b.queues[name] = ch
	}
	return ch
}

type fakeAmqpChannel struct {
	broker    *fakeAmqpBroker
	prefetch  int
	closed    chan struct{}
	closeOnce sync.Once
}

func newFakeAmqpChannel(b *fakeAmqpBroker) *fakeAmqpChannel {
	return &fakeAmqpChannel{broker: b, closed: make(chan struct{})}
}

func (c *fakeAmqpChannel) Qos(n, _ int, _ bool) error {
	c.prefetch = n
	return nil
}

func (c *fakeAmqpChannel) QueueDeclare(name string, durable, _, _ bool, _ bool, _ amqp091.Table) (amqp091.Queue, error) {
	c.broker.mu.Lock()
	c.broker.declared[name] = durable
	c.broker.mu.Unlock()
	c.broker.queue(name)
	return amqp091.Queue{Name: name}, nil
}

func (c *fakeAmqpChannel) ConsumeWithContext(ctx context.Context, queue, _ string, autoAck, _, _, _ bool, _ amqp091.Table) (<-chan amqp091.Delivery, error) {
	if autoAck {
		return nil, errors.New("test requires manual ack")
	}
	src := c.broker.queue(queue)
	out := make(chan amqp091.Delivery, 256)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				// 模拟 basic.cancel：停止拉取新消息，但已推入 out 的在途消息仍可被消费 Ack
				return
			case <-c.closed:
				return
			case d := <-src:
				select {
				case out <- d:
				case <-ctx.Done():
					out <- d
					return
				case <-c.closed:
					return
				}
			}
		}
	}()
	return out, nil
}

func (c *fakeAmqpChannel) PublishWithContext(ctx context.Context, exchange, key string, _, _ bool, msg amqp091.Publishing) error {
	select {
	case <-c.closed:
		return errors.New("channel closed")
	default:
	}
	c.broker.mu.Lock()
	c.broker.published = append(c.broker.published, publishedMsg{exchange: exchange, key: key, msg: msg})
	c.broker.mu.Unlock()
	c.broker.queue(key) <- amqp091.Delivery{
		Body:         msg.Body,
		Headers:      msg.Headers,
		Acknowledger: &countingAcker{},
	}
	return nil
}

func (c *fakeAmqpChannel) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

type countingAcker struct {
	acks  int32
	nacks int32
}

func (a *countingAcker) Ack(_ uint64, _ bool) error {
	atomic.AddInt32(&a.acks, 1)
	return nil
}
func (a *countingAcker) Nack(_ uint64, _, _ bool) error {
	atomic.AddInt32(&a.nacks, 1)
	return nil
}
func (a *countingAcker) Reject(_ uint64, _ bool) error { return nil }

func newTestRabbitDriver(t *testing.T, cfg Config) (*RabbitMQDriver, *fakeAmqpBroker) {
	t.Helper()
	broker := newFakeAmqpBroker()
	if cfg.URL == "" {
		cfg.URL = "amqp://guest:guest@fake:5672/"
	}
	d, err := newWithDeps(mock.NewMockLog(), cfg, func(ctx context.Context, url string, timeout time.Duration) (amqpConn, error) {
		return &fakeAmqpConn{broker: broker}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	return d, broker
}

type fakeAmqpConn struct {
	broker *fakeAmqpBroker
	closed bool
}

func (c *fakeAmqpConn) Channel() (amqpChannel, error) { return newFakeAmqpChannel(c.broker), nil }
func (c *fakeAmqpConn) Close() error                  { c.closed = true; return nil }
func (c *fakeAmqpConn) CloseDeadline(time.Time) error { return c.Close() }

type rabbitTestJob struct {
	sig string
	fn  func(args ...any) error
}

func (j *rabbitTestJob) Signature() string        { return j.sig }
func (j *rabbitTestJob) Handle(args ...any) error { return j.fn(args...) }

// ── 测试 ─────────────────────────────────────────────────────────────

func TestRabbitMQConfigValidation(t *testing.T) {
	if _, err := New(mock.NewMockLog(), Config{}); err == nil {
		t.Fatal("expected error for empty URL")
	}
	_, err := New(mock.NewMockLog(), Config{
		URL:         "amqp://guest:guest@127.0.0.1:1/",
		DialTimeout: 300 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("expected connection error for unreachable rabbitmq")
	}
}

func TestRabbitMQDispatchAndConsume(t *testing.T) {
	d, broker := newTestRabbitDriver(t, Config{Workers: 2, Queues: []string{"default", "emails"}})

	var got []any
	done := make(chan struct{})
	Register("rabbit:echo", func() contracts.QueueJob {
		return &rabbitTestJob{sig: "rabbit:echo", fn: func(args ...any) error {
			got = args
			close(done)
			return nil
		}}
	})

	job := &rabbitTestJob{sig: "rabbit:echo"}
	if err := d.Job(job, []contracts.QueueArg{
		{Type: "string", Value: "hello"},
		{Type: "int", Value: 42},
	}).OnQueue("emails").Dispatch(); err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("rabbitmq job not consumed in time")
	}
	if len(got) != 2 || got[0] != "hello" || got[1] != float64(42) {
		t.Fatalf("got = %#v, want [hello 42]", got)
	}

	broker.mu.Lock()
	defer broker.mu.Unlock()
	if !broker.declared["gofast.emails"] {
		t.Fatal("gofast.emails queue should be declared durable")
	}
	if len(broker.published) != 1 {
		t.Fatalf("published = %d, want 1", len(broker.published))
	}
	pm := broker.published[0]
	if pm.exchange != "" || pm.key != "gofast.emails" || pm.msg.DeliveryMode != amqp091.Persistent {
		t.Fatalf("unexpected publish: %+v", pm)
	}
	var p driverkit.Payload
	if err := json.Unmarshal(pm.msg.Body, &p); err != nil || p.Queue != "emails" {
		t.Fatalf("unexpected payload: %s (%v)", pm.msg.Body, err)
	}
}

func TestRabbitMQPublishToUndeclaredQueue(t *testing.T) {
	// 生产者只消费 default，但向 orders 投递时必须自动声明持久化队列，否则默认交换机会静默丢消息
	d, broker := newTestRabbitDriver(t, Config{Queues: []string{"default"}})
	job := &rabbitTestJob{sig: "rabbit:auto_declare", fn: func(...any) error { return nil }}
	Register("rabbit:auto_declare", func() contracts.QueueJob { return job })

	if err := d.Job(job, nil).OnQueue("orders").Dispatch(); err != nil {
		t.Fatal(err)
	}
	broker.mu.Lock()
	defer broker.mu.Unlock()
	if durable, ok := broker.declared["gofast.orders"]; !ok || !durable {
		t.Fatalf("expected gofast.orders to be auto-declared as durable, declared=%v", broker.declared)
	}
	if len(broker.published) != 1 || broker.published[0].key != "gofast.orders" {
		t.Fatalf("unexpected published messages: %+v", broker.published)
	}
}

func TestRabbitMQDefaultQueue(t *testing.T) {
	d, broker := newTestRabbitDriver(t, Config{})
	job := &rabbitTestJob{sig: "rabbit:default", fn: func(...any) error { return nil }}
	Register("rabbit:default", func() contracts.QueueJob { return job })
	if err := d.Job(job, nil).Dispatch(); err != nil {
		t.Fatal(err)
	}
	broker.mu.Lock()
	defer broker.mu.Unlock()
	if len(broker.published) != 1 || broker.published[0].key != "gofast.default" {
		t.Fatalf("expected gofast.default, got %+v", broker.published)
	}
}

func TestRabbitMQDelay(t *testing.T) {
	d, broker := newTestRabbitDriver(t, Config{})
	done := make(chan time.Time, 1)
	Register("rabbit:delay", func() contracts.QueueJob {
		return &rabbitTestJob{sig: "rabbit:delay", fn: func(...any) error {
			done <- time.Now()
			return nil
		}}
	})

	start := time.Now()
	job := &rabbitTestJob{sig: "rabbit:delay"}
	if err := d.Job(job, nil).Delay(start.Add(150 * time.Millisecond)).Dispatch(); err != nil {
		t.Fatal(err)
	}
	broker.mu.Lock()
	n := len(broker.published)
	broker.mu.Unlock()
	if n != 0 {
		t.Fatalf("delayed message should not publish immediately, got %d", n)
	}

	select {
	case at := <-done:
		if at.Sub(start) < 140*time.Millisecond {
			t.Fatalf("executed too early: %v", at.Sub(start))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("delayed job not executed")
	}
}

func TestRabbitMQRetry(t *testing.T) {
	d, _ := newTestRabbitDriver(t, Config{})

	var attempts int32
	done := make(chan struct{})
	Register("rabbit:retry", func() contracts.QueueJob {
		return &rabbitTestJob{sig: "rabbit:retry", fn: func(...any) error {
			n := atomic.AddInt32(&attempts, 1)
			if n < 3 {
				return errors.New("transient")
			}
			close(done)
			return nil
		}}
	})

	job := &rabbitTestJob{sig: "rabbit:retry"}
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

func TestRabbitMQGracefulStopDrainsInflight(t *testing.T) {
	d, broker := newTestRabbitDriver(t, Config{Workers: 4})
	var done int32
	Register("rabbit:slow", func() contracts.QueueJob {
		return &rabbitTestJob{sig: "rabbit:slow", fn: func(...any) error {
			time.Sleep(20 * time.Millisecond)
			atomic.AddInt32(&done, 1)
			return nil
		}}
	})
	job := &rabbitTestJob{sig: "rabbit:slow"}
	for i := 0; i < 8; i++ {
		if err := d.Job(job, nil).Dispatch(); err != nil {
			t.Fatal(err)
		}
	}
	// 等待全部 8 条已从 broker 拉取到消费者缓冲区（模拟 Prefetch 预取完成）
	deadline := time.Now().Add(2 * time.Second)
	for len(broker.queue("gofast.default")) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("prefetch timeout")
		}
		time.Sleep(2 * time.Millisecond)
	}
	d.Stop()
	if n := atomic.LoadInt32(&done); n != 8 {
		t.Fatalf("graceful Stop must drain in-flight jobs, got %d/8", n)
	}
}

func TestRabbitMQDispatchSyncAndStop(t *testing.T) {
	d, broker := newTestRabbitDriver(t, Config{})
	called := false
	job := &rabbitTestJob{sig: "rabbit:sync", fn: func(...any) error { called = true; return nil }}
	if err := d.Job(job, nil).DispatchSync(); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("DispatchSync should run inline")
	}
	broker.mu.Lock()
	n := len(broker.published)
	broker.mu.Unlock()
	if n != 0 {
		t.Fatal("DispatchSync must not publish")
	}

	d.Stop()
	if err := d.Job(job, nil).Dispatch(); err == nil {
		t.Fatal("expected error after Stop")
	}
	d.Stop()
}
