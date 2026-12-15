package kafka_driver

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/mock"
)

// TestKafkaIntegration 真实 Kafka 端到端测试。
// 运行方式：KAFKA_BROKERS=192.168.110.223:9092 go test ./queue/kafka_driver/ -run Integration -v
func TestKafkaIntegration(t *testing.T) {
	brokersEnv := os.Getenv("KAFKA_BROKERS")
	if brokersEnv == "" {
		t.Skip("KAFKA_BROKERS not set, skipping kafka integration test")
	}
	brokers := strings.Split(brokersEnv, ",")
	topic := os.Getenv("KAFKA_TEST_TOPIC")
	if topic == "" {
		topic = "gofast-queue-it"
	}

	d, err := New(mock.NewMockLog(), Config{
		Brokers:  brokers,
		Topic:    topic,
		GroupID:  topic + "-group",
		Queues:   []string{"default", "emails"},
		Workers:  1,
		Username: os.Getenv("KAFKA_USERNAME"),
		Password: os.Getenv("KAFKA_PASSWORD"),
	})
	if err != nil {
		t.Fatalf("New kafka driver: %v", err)
	}
	defer d.Stop()

	for _, q := range []string{"", "emails"} {
		sig := "kafka:it:" + q
		done := make(chan []any, 1)
		Register(sig, func() contracts.QueueJob {
			return &kafkaTestJob{sig: sig, fn: func(args ...any) error {
				done <- args
				return nil
			}}
		})
		p := d.Job(&kafkaTestJob{sig: sig}, []contracts.QueueArg{{Type: "string", Value: "real-kafka"}})
		if q != "" {
			p = p.OnQueue(q)
		}
		if err := p.Dispatch(); err != nil {
			t.Fatalf("Dispatch(%q): %v", q, err)
		}
		select {
		case args := <-done:
			if len(args) != 1 || args[0] != "real-kafka" {
				t.Fatalf("queue %q args = %#v", q, args)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("queue %q timed out waiting for kafka message", q)
		}
	}
}
