package redis_driver

import (
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

// Job 创建单个任务的待派发对象。
func (r *RedisDriver) Job(job contracts.QueueJob, args []contracts.QueueArg) contracts.QueuePending {
	return driverkit.NewPending(r, defaultQueueName, "redis", []contracts.QueueChain{{Job: job, Args: args}})
}

// Chain 创建链式任务的待派发对象。
func (r *RedisDriver) Chain(jobs []contracts.QueueChain) contracts.QueuePending {
	return driverkit.NewPending(r, defaultQueueName, "redis", jobs)
}

// Enqueue 实现 driverkit.Enqueuer，将任务推送到 Redis 队列。
func (r *RedisDriver) Enqueue(p *driverkit.Pending) error {
	return r.enqueue(p)
}
