package rabbitmq_driver

import (
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

// Register 注册任务类型（签名 → 工厂函数），供 RabbitMQ 消费者反序列化后重新实例化。
// 注册表由 queue/internal/driverkit 共享，redis / kafka / rabbitmq 驱动均可解析。
func Register(signature string, factory func() contracts.QueueJob) {
	driverkit.Register(signature, factory)
}

// GetJob 从注册表中获取任务的新实例。
func GetJob(signature string) contracts.QueueJob {
	return driverkit.GetJob(signature)
}
