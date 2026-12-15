package kafka_driver

import (
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

// Job 创建单个任务的待派发对象。
func (k *KafkaDriver) Job(job contracts.QueueJob, args []contracts.QueueArg) contracts.QueuePending {
	return driverkit.NewPending(k, defaultQueueName, "kafka", []contracts.QueueChain{{Job: job, Args: args}})
}

// Chain 创建链式任务的待派发对象。
func (k *KafkaDriver) Chain(jobs []contracts.QueueChain) contracts.QueuePending {
	return driverkit.NewPending(k, defaultQueueName, "kafka", jobs)
}

// Enqueue 实现 driverkit.Enqueuer，将任务写入 Kafka。
func (k *KafkaDriver) Enqueue(p *driverkit.Pending) error {
	return k.enqueue(p)
}
