package redis_driver

import (
	"testing"

	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

type sharedJob struct{ sig string }

func (j *sharedJob) Signature() string   { return j.sig }
func (j *sharedJob) Handle(...any) error { return nil }

func TestRegisterSharedAcrossDrivers(t *testing.T) {
	Register("redis:shared", func() contracts.QueueJob { return &sharedJob{sig: "redis:shared"} })
	if got := driverkit.GetJob("redis:shared"); got == nil || got.Signature() != "redis:shared" {
		t.Fatalf("expected driverkit to resolve job registered via redis_driver.Register, got %v", got)
	}
}

func TestPendingSyncAndBuilder(t *testing.T) {
	r := &RedisDriver{}
	called := false
	job := &sharedJob{sig: "redis:sync"}
	_ = called
	p := r.Job(job, []contracts.QueueArg{{Type: "string", Value: "v"}}).
		OnQueue("q1").
		OnConnection("c1").
		Retry(2)
	dp := p.(*driverkit.Pending)
	if dp.GetQueue() != "q1" || dp.GetConnection() != "c1" || dp.GetRetry() != 2 {
		t.Fatalf("unexpected pending: queue=%q conn=%q retry=%d", dp.GetQueue(), dp.GetConnection(), dp.GetRetry())
	}
	if err := p.DispatchSync(); err != nil {
		t.Fatalf("DispatchSync error: %v", err)
	}
}
