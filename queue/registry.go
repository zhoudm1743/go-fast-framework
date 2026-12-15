package queue

import (
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

// RegisterJob 注册队列任务工厂（签名 → 工厂函数），供持久化驱动（redis / kafka / rabbitmq）
// 反序列化后重建任务实例。各驱动子包的 Register 与内核模块（如 notify、event）共享同一注册表。
func RegisterJob(signature string, factory func() contracts.QueueJob) {
	driverkit.Register(signature, factory)
}

// GetJob 按签名从共享注册表创建任务实例；未注册时返回 nil。
func GetJob(signature string) contracts.QueueJob {
	return driverkit.GetJob(signature)
}
