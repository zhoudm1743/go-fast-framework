package facades_test

import (
	"sync"
	"testing"

	"github.com/zhoudm1743/go-fast-framework/facades"
	"github.com/zhoudm1743/go-fast-framework/foundation"
	"github.com/zhoudm1743/go-fast-framework/mock"
)

func TestFacades_AppAtomicConcurrentAccess(t *testing.T) {
	prev := facades.App()
	defer facades.SetApp(prev)

	app1 := foundation.NewApplication(".")
	app2 := foundation.NewApplication(".")
	facades.SetApp(app1)

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			facades.SetApp(app1)
		}()
		go func() {
			defer wg.Done()
			_ = facades.App()
			facades.SetApp(app2)
		}()
	}
	wg.Wait()

	cur := facades.App()
	if cur != app1 && cur != app2 {
		t.Fatalf("unexpected global app: %v", cur)
	}
}

func TestFacades_SwappedInstanceVisibleWithoutStaleCache(t *testing.T) {
	prev := facades.App()
	defer facades.SetApp(prev)

	app := foundation.NewApplication(".")
	ml1 := mock.NewMockLog()
	ml2 := mock.NewMockLog()
	app.Instance("log", ml1)
	facades.SetApp(app)

	if facades.Log() != ml1 {
		t.Fatal("expected first log instance")
	}
	// 模拟 mock.Manager.Swap 动态替换容器实例，Facade 必须立即拿到新实例
	app.Instance("log", ml2)
	if facades.Log() != ml2 {
		t.Fatal("facade returned stale cached instance after Instance override")
	}
}

func TestFacades_BootAutoSetsGlobalApp(t *testing.T) {
	prev := facades.App()
	defer facades.SetApp(prev)

	ml := mock.NewMockLog()
	app := foundation.NewApplication(".")
	app.Singleton("log", func(a foundation.Application) (any, error) { return ml, nil })
	app.Boot()

	if facades.App() != app {
		t.Fatal("AppSetter hook should set global facades app during Boot")
	}
	if facades.Log() != ml {
		t.Fatal("facades.Log should resolve service from booted app")
	}
}
