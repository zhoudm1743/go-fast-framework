package rabbitmq_driver

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/mock"
)

// TestRabbitMQIntegration 真实 RabbitMQ 端到端测试。
// 运行方式：RABBITMQ_URL=amqp://rabbitmq:rabbitmq@127.0.0.1:5672/ go test ./queue/rabbitmq_driver/ -run Integration -v
func TestRabbitMQIntegration(t *testing.T) {
	url := os.Getenv("RABBITMQ_URL")
	if url == "" {
		t.Skip("RABBITMQ_URL not set, skipping rabbitmq integration test")
	}
	prefix := fmt.Sprintf("gofast_it_%d", time.Now().UnixNano())

	d, err := New(mock.NewMockLog(), Config{
		URL:     url,
		Prefix:  prefix,
		Queues:  []string{"default", "emails"},
		Workers: 2,
	})
	if err != nil {
		t.Fatalf("New rabbitmq driver: %v", err)
	}
	defer d.Stop()

	for _, q := range []string{"", "emails"} {
		sig := "rabbit:it:" + q
		done := make(chan []any, 1)
		Register(sig, func() contracts.QueueJob {
			return &rabbitTestJob{sig: sig, fn: func(args ...any) error {
				done <- args
				return nil
			}}
		})
		p := d.Job(&rabbitTestJob{sig: sig}, []contracts.QueueArg{{Type: "string", Value: "real-rabbitmq"}})
		if q != "" {
			p = p.OnQueue(q)
		}
		if err := p.Dispatch(); err != nil {
			t.Fatalf("Dispatch(%q): %v", q, err)
		}
		select {
		case args := <-done:
			if len(args) != 1 || args[0] != "real-rabbitmq" {
				t.Fatalf("queue %q args = %#v", q, args)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("queue %q timed out waiting for rabbitmq message", q)
		}
	}

	// 延迟投递
	delaySig := "rabbit:it:delay"
	delayDone := make(chan time.Time, 1)
	Register(delaySig, func() contracts.QueueJob {
		return &rabbitTestJob{sig: delaySig, fn: func(...any) error {
			delayDone <- time.Now()
			return nil
		}}
	})
	start := time.Now()
	if err := d.Job(&rabbitTestJob{sig: delaySig}, nil).Delay(start.Add(200 * time.Millisecond)).Dispatch(); err != nil {
		t.Fatal(err)
	}
	select {
	case at := <-delayDone:
		if at.Sub(start) < 180*time.Millisecond {
			t.Fatalf("delay too short: %v", at.Sub(start))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("delayed rabbitmq job timed out")
	}

	// 队列中应无残留未确认消息
	d.Stop()
}
