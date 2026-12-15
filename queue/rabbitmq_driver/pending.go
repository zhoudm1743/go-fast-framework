package rabbitmq_driver

import (
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

// Job 创建单个任务的待派发对象。
func (r *RabbitMQDriver) Job(job contracts.QueueJob, args []contracts.QueueArg) contracts.QueuePending {
	return driverkit.NewPending(r, defaultQueueName, "rabbitmq", []contracts.QueueChain{{Job: job, Args: args}})
}

// Chain 创建链式任务的待派发对象。
func (r *RabbitMQDriver) Chain(jobs []contracts.QueueChain) contracts.QueuePending {
	return driverkit.NewPending(r, defaultQueueName, "rabbitmq", jobs)
}

// Enqueue 实现 driverkit.Enqueuer，将任务发布到 RabbitMQ。
func (r *RabbitMQDriver) Enqueue(p *driverkit.Pending) error {
	return r.enqueue(p)
}
