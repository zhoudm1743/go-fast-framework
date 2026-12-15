package queue

import (
	"testing"

	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/mock"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

func TestMemoryPubSubConformance(t *testing.T) {
	driverkit.RunPubSubConformance(t, func(t *testing.T) contracts.Queue {
		q := New(mock.NewMockLog(), WithWorkers(4))
		t.Cleanup(func() { q.(*manager).Stop() })
		return q
	})
}
