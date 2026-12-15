package driverkit

import (
	"time"

	"github.com/zhoudm1743/go-fast-framework/contracts"
)

// Enqueuer 由具体队列驱动实现，将待派发任务写入底层 broker。
type Enqueuer interface {
	Enqueue(p *Pending) error
}

// Pending 持久化驱动的待派发任务构建器（实现 contracts.QueuePending）。
type Pending struct {
	enqueuer   Enqueuer
	defaultQue string
	driver     string

	jobs       []contracts.QueueChain
	queue      string
	connection string
	delay      time.Time
	retry      int
}

// NewPending 创建待派发任务；defaultQue 在 Dispatch 时队列为空时生效。
func NewPending(e Enqueuer, defaultQue, driver string, jobs []contracts.QueueChain) *Pending {
	return &Pending{enqueuer: e, defaultQue: defaultQue, driver: driver, jobs: jobs}
}

func (p *Pending) GetJobs() []contracts.QueueChain { return p.jobs }
func (p *Pending) GetQueue() string                { return p.queue }
func (p *Pending) GetConnection() string           { return p.connection }
func (p *Pending) GetDelay() time.Time             { return p.delay }
func (p *Pending) GetRetry() int                   { return p.retry }

func (p *Pending) OnQueue(queue string) contracts.QueuePending {
	p.queue = queue
	return p
}

func (p *Pending) OnConnection(connection string) contracts.QueuePending {
	p.connection = connection
	return p
}

func (p *Pending) Delay(delay time.Time) contracts.QueuePending {
	p.delay = delay
	return p
}

func (p *Pending) Retry(times int) contracts.QueuePending {
	p.retry = times
	return p
}

// Dispatch 推送到底层队列异步执行。
func (p *Pending) Dispatch() error {
	if p.queue == "" {
		p.queue = p.defaultQue
	}
	return p.enqueuer.Enqueue(p)
}

// DispatchSync 同步立即执行（不走队列），仍按顺序执行任务链。
func (p *Pending) DispatchSync() error {
	return ExecChain(p.jobs, p.driver)
}
