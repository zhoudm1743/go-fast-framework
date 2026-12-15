package messaging

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/mock"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

func TestMessagingLiveConformance(t *testing.T) {
	rmqURL := os.Getenv("RABBITMQ_URL")
	redisAddr := os.Getenv("REDIS_ADDR")
	if rmqURL == "" || redisAddr == "" {
		t.Skip("RABBITMQ_URL or REDIS_ADDR not set, skipping live messaging conformance")
	}
	driverkit.RunPubSubConformance(t, func(t *testing.T) contracts.Queue {
		e, err := New(mock.NewMockLog(), Config{
			QueuePrefix:    "gofast_msg_live",
			RabbitMQURL:    rmqURL,
			Exchange:       "gofast_msg_live.exchange",
			RedisAddr:      redisAddr,
			RedisPassword:  os.Getenv("REDIS_PASSWORD"),
			SpillDir:       t.TempDir(),
			DelayPoll:      50 * time.Millisecond,
			ReconnectDelay: 500 * time.Millisecond,
			PublishTimeout: 2 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = e.Close(context.Background()) })
		return e
	})
}
