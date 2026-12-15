package rabbitmq_driver

import (
	"os"
	"testing"

	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/mock"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

func TestRabbitMQPubSubConformance(t *testing.T) {
	driverkit.RunPubSubConformance(t, func(t *testing.T) contracts.Queue {
		q, _ := newTestRabbitDriver(t, Config{Workers: 4})
		return q
	})
}

func TestRabbitMQPubSubLive(t *testing.T) {
	url := os.Getenv("RABBITMQ_URL")
	if url == "" {
		t.Skip("RABBITMQ_URL not set")
	}
	driverkit.RunPubSubConformance(t, func(t *testing.T) contracts.Queue {
		d, err := New(mock.NewMockLog(), Config{
			URL:     url,
			Prefix:  "gofast_ps_live",
			Queues:  []string{},
			Workers: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(d.Stop)
		return d
	})
}
