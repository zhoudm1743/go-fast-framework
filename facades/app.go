package facades

import (
	"sync/atomic"

	"github.com/zhoudm1743/go-fast-framework/foundation"
)

type appHolder struct {
	app foundation.Application
}

var currentApp atomic.Pointer[appHolder]

func init() {
	foundation.AppSetter = SetApp
}

// SetApp 设置全局 Application 实例（框架启动时调用一次）。
// 使用原子指针存储，并发读写安全。
func SetApp(a foundation.Application) {
	currentApp.Store(&appHolder{app: a})
}

// App 获取全局 Application 实例。
func App() foundation.Application {
	h := currentApp.Load()
	if h == nil {
		return nil
	}
	return h.app
}
