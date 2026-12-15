package driverkit

import (
	"sync"

	"github.com/zhoudm1743/go-fast-framework/contracts"
)

var (
	jobRegistry   = make(map[string]func() contracts.QueueJob)
	jobRegistryMu sync.RWMutex
)

// Register 注册任务类型（签名 → 工厂函数），供持久化队列驱动反序列化后重新实例化。
func Register(signature string, factory func() contracts.QueueJob) {
	if signature == "" || factory == nil {
		return
	}
	jobRegistryMu.Lock()
	defer jobRegistryMu.Unlock()
	jobRegistry[signature] = factory
}

// GetJob 从注册表中获取任务的新实例；未注册时返回 nil。
func GetJob(signature string) contracts.QueueJob {
	jobRegistryMu.RLock()
	factory, ok := jobRegistry[signature]
	jobRegistryMu.RUnlock()
	if !ok {
		return nil
	}
	return factory()
}
