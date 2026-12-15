package kafka_driver

import (
	"testing"

	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/mock"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

func TestKafkaPubSubConformance(t *testing.T) {
	driverkit.RunPubSubConformance(t, func(t *testing.T) contracts.Queue {
		q, _ := newTestKafkaDriver(t, Config{Workers: 2})
		return q
	})
}

var _ = mock.NewMockLog
