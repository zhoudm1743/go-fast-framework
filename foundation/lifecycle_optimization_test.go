package foundation

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func runWithTimeout(t *testing.T, timeout time.Duration, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatalf("operation timed out after %v (possible deadlock)", timeout)
	}
}

// ── 延迟 Provider：错误返回、重试、防死锁 ─────────────────────────────

type flakyDeferredProvider struct {
	keys       []string
	regCount   atomic.Int32
	bootCount  atomic.Int32
	bootDelay  time.Duration
	inFlight   atomic.Int32
	maxInFlght atomic.Int32
	bootFn     func(app Application, attempt int32) error
}

func (p *flakyDeferredProvider) Register(app Application) {
	p.regCount.Add(1)
	for _, key := range p.keys {
		k := key
		app.Singleton(k, func(a Application) (any, error) {
			return "val-" + k, nil
		})
	}
}

func (p *flakyDeferredProvider) Boot(app Application) error {
	p.bootCount.Add(1)
	cur := p.inFlight.Add(1)
	for {
		old := p.maxInFlght.Load()
		if cur <= old || p.maxInFlght.CompareAndSwap(old, cur) {
			break
		}
	}
	defer p.inFlight.Add(-1)
	if p.bootDelay > 0 {
		time.Sleep(p.bootDelay)
	}
	return p.bootFn(app, p.bootCount.Load())
}

func (p *flakyDeferredProvider) DeferredServices() []string { return p.keys }

func TestDeferred_MakeReturnsErrorNotPanicAndRetries(t *testing.T) {
	dp := &flakyDeferredProvider{
		keys: []string{"lazy"},
		bootFn: func(app Application, attempt int32) error {
			if attempt <= 2 {
				return fmt.Errorf("network down (attempt %d)", attempt)
			}
			return nil
		},
	}
	app := NewApplication(".")
	app.SetProviders([]ServiceProvider{dp})
	app.Boot()

	for i := 1; i <= 2; i++ {
		_, err := app.Make("lazy") // 不应 panic
		if err == nil || !strings.Contains(err.Error(), "network down") {
			t.Fatalf("expected deferred error %d, got %v", i, err)
		}
	}

	v, err := app.Make("lazy")
	if err != nil || v != "val-lazy" {
		t.Fatalf("expected retry success, got v=%v err=%v", v, err)
	}
	v2, err := app.Make("lazy")
	if err != nil || v2 != "val-lazy" {
		t.Fatalf("expected cached result, got v=%v err=%v", v2, err)
	}
	if dp.regCount.Load() != 1 {
		t.Fatalf("Register should run once, got %d", dp.regCount.Load())
	}
	if dp.bootCount.Load() != 3 {
		t.Fatalf("Boot should run 3 times (2 fail + 1 success), got %d", dp.bootCount.Load())
	}
}

func TestDeferred_MustMakePanicsOnDeferredFailure(t *testing.T) {
	dp := &flakyDeferredProvider{
		keys: []string{"lazy"},
		bootFn: func(app Application, attempt int32) error {
			return errors.New("permanent failure")
		},
	}
	app := NewApplication(".")
	app.SetProviders([]ServiceProvider{dp})
	app.Boot()

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("MustMake should panic when deferred Boot fails")
		}
	}()
	app.MustMake("lazy")
}

func TestDeferred_ConcurrentFailureSingleFlightAndMaxInFlightOne(t *testing.T) {
	dp := &flakyDeferredProvider{
		keys:      []string{"lazy"},
		bootDelay: 15 * time.Millisecond,
		bootFn: func(app Application, attempt int32) error {
			if attempt == 1 {
				return errors.New("temporary")
			}
			return nil
		},
	}
	app := NewApplication(".")
	app.SetProviders([]ServiceProvider{dp})
	app.Boot()

	// 第一波：并发 50 个调用共享第一次失败结果，但绝不并发执行多个 Boot
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := app.Make("lazy")
			if err == nil {
				t.Error("expected first wave to fail")
			}
		}()
	}
	wg.Wait()

	if dp.maxInFlght.Load() != 1 {
		t.Fatalf("Boot executed concurrently (max in flight = %d), want 1", dp.maxInFlght.Load())
	}
	// 后续重试成功
	v, err := app.Make("lazy")
	if err != nil || v != "val-lazy" {
		t.Fatalf("expected success after retry, got %v %v", v, err)
	}
	if dp.maxInFlght.Load() != 1 {
		t.Fatalf("Boot executed concurrently after retry (max in flight = %d)", dp.maxInFlght.Load())
	}
}

func TestDeferred_SiblingKeyResolutionDuringBootNoDeadlock(t *testing.T) {
	dp := &siblingDeferredProvider{}
	app := NewApplication(".")
	app.SetProviders([]ServiceProvider{dp})
	app.Boot()

	runWithTimeout(t, 3*time.Second, func() {
		v, err := app.Make("lazyA")
		if err != nil {
			t.Fatalf("Make lazyA failed: %v", err)
		}
		if v != "A" {
			t.Fatalf("expected A, got %v", v)
		}
		if vb, err := app.Make("lazyB"); err != nil || vb != "fromB" {
			t.Fatalf("expected lazyB fromB, got v=%v err=%v", vb, err)
		}
	})
}

type siblingDeferredProvider struct{}

func (p *siblingDeferredProvider) Register(app Application) {
	app.Singleton("lazyA", func(a Application) (any, error) { return "A", nil })
	app.Singleton("lazyB", func(a Application) (any, error) { return "fromB", nil })
}
func (p *siblingDeferredProvider) Boot(app Application) error {
	// 在 Boot 中解析同一延迟 Provider 声明的另一个 key，旧实现会死锁在 sync.Once 上
	_ = app.MustMake("lazyB")
	return nil
}
func (p *siblingDeferredProvider) DeferredServices() []string {
	return []string{"lazyA", "lazyB"}
}

// ── 单例：循环依赖检测与并发单飞 ──────────────────────────────────────

func TestSingleton_CircularDependencyReturnsChainError(t *testing.T) {
	app := NewApplication(".")
	app.Singleton("svcA", func(a Application) (any, error) {
		return a.Make("svcB")
	})
	app.Singleton("svcB", func(a Application) (any, error) {
		return a.Make("svcA")
	})
	app.Singleton("self", func(a Application) (any, error) {
		return a.Make("self")
	})

	runWithTimeout(t, 3*time.Second, func() {
		_, err := app.Make("svcA")
		if err == nil || !strings.Contains(err.Error(), "circular dependency") || !strings.Contains(err.Error(), "svcA -> svcB -> svcA") {
			t.Fatalf("expected cycle chain error, got: %v", err)
		}
		_, err = app.Make("self")
		if err == nil || !strings.Contains(err.Error(), "self -> self") {
			t.Fatalf("expected self cycle error, got: %v", err)
		}
	})

	// 循环失败不应污染后续正常绑定解析
	app.Singleton("ok", func(a Application) (any, error) { return 42, nil })
	if app.MustMake("ok").(int) != 42 {
		t.Fatal("unrelated service should still resolve")
	}
}

func TestSingleton_CircularDependencyViaMustMakeNoDeadlock(t *testing.T) {
	app := NewApplication(".")
	app.Singleton("a", func(a Application) (any, error) {
		return a.MustMake("b"), nil
	})
	app.Singleton("b", func(a Application) (any, error) {
		return a.MustMake("a"), nil
	})

	runWithTimeout(t, 3*time.Second, func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic for circular dependency via MustMake")
			}
		}()
		app.MustMake("a")
	})
}

func TestSingleton_ConcurrentSlowFactoryOnlyRunsOnce(t *testing.T) {
	app := NewApplication(".")
	var calls atomic.Int32
	app.Singleton("slow", func(a Application) (any, error) {
		calls.Add(1)
		time.Sleep(20 * time.Millisecond)
		return &struct{ X int }{X: 7}, nil
	})

	const n = 64
	results := make([]any, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = app.MustMake("slow")
		}(i)
	}
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("slow factory ran %d times, want 1", calls.Load())
	}
	first := results[0]
	for i, r := range results {
		if r != first {
			t.Fatalf("goroutine %d got different instance", i)
		}
	}
}

func TestContainer_BindSwapAndUnbindVisibleImmediately(t *testing.T) {
	app := NewApplication(".")
	app.Singleton("svc", func(a Application) (any, error) { return "orig", nil })
	if app.MustMake("svc") != "orig" {
		t.Fatal("expected orig")
	}
	// Mock 替换（Instance 覆盖已缓存单例）
	app.Instance("svc", "mocked")
	if app.MustMake("svc") != "mocked" {
		t.Fatal("expected mocked instance after Instance override")
	}
	app.Unbind("svc")
	_, err := app.Make("svc")
	if !errors.Is(err, ErrServiceNotFound) {
		t.Fatalf("expected ErrServiceNotFound after Unbind, got %v", err)
	}
}

// ── Boot：并发等待真正完成、失败状态干净可重试 ─────────────────────────

type slowBootProvider struct {
	name        string
	sleep       time.Duration
	bootedFlag  *atomic.Bool
	bindLateKey string
	sawBooted   bool
}

func (p *slowBootProvider) Register(app Application) {}
func (p *slowBootProvider) Boot(app Application) error {
	if p.sleep > 0 {
		time.Sleep(p.sleep)
	}
	p.sawBooted = app.IsBooted()
	if p.bindLateKey != "" {
		app.Instance(p.bindLateKey, "ready")
	}
	p.bootedFlag.Store(true)
	return nil
}

func TestBoot_ConcurrentCallersWaitUntilFullyBooted(t *testing.T) {
	var flag atomic.Bool
	app := NewApplication(".")
	app.SetProviders([]ServiceProvider{&slowBootProvider{
		sleep:       30 * time.Millisecond,
		bootedFlag:  &flag,
		bindLateKey: "lateKey",
	}})

	const n = 20
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			app.Boot()
			// Boot() 返回后必须立即可用 Boot 阶段注册的实例
			if v, err := app.Make("lateKey"); err != nil || v != "ready" {
				t.Errorf("Boot returned before completion: v=%v err=%v", v, err)
			}
			if !app.IsBooted() {
				t.Error("IsBooted should be true after Boot returns")
			}
		}()
	}
	wg.Wait()

	if app.(*application).providers == nil {
		t.Fatal("providers should exist")
	}
	// Boot 未完成时 IsBooted 应为 false
	app2 := NewApplication(".")
	var flag2 atomic.Bool
	p2 := &slowBootProvider{sleep: 10 * time.Millisecond, bootedFlag: &flag2}
	app2.SetProviders([]ServiceProvider{p2})
	app2.Boot()
	if p2.sawBooted {
		t.Fatal("IsBooted must be false while Boot phases are still running")
	}
}

type retryBootProvider struct{ fail atomic.Bool }

func (p *retryBootProvider) Register(app Application) { app.Instance("readyAfterBoot", "ok") }
func (p *retryBootProvider) Boot(app Application) error {
	if p.fail.Load() {
		return errors.New("boot failure")
	}
	return nil
}

func TestBoot_FailureAllowsRetryAndConcurrentWaitersSeeFailure(t *testing.T) {
	p := &retryBootProvider{}
	p.fail.Store(true)
	app := NewApplication(".")
	app.SetProviders([]ServiceProvider{p})

	// 并发调用者：在首个引导失败时也必须 panic，不能静默拿到半引导状态
	var wg sync.WaitGroup
	var panicCount atomic.Int32
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			defer func() {
				if r := recover(); r != nil {
					panicCount.Add(1)
				}
			}()
			app.Boot()
		}()
	}
	close(start)
	wg.Wait()

	if app.IsBooted() {
		t.Fatal("IsBooted must be false after failed boot")
	}
	if panicCount.Load() != 8 {
		t.Fatalf("expected all 8 concurrent Boot callers to panic on failure, got %d", panicCount.Load())
	}

	// 恢复后重试 Boot 成功
	p.fail.Store(false)
	app.Boot()
	if !app.IsBooted() || app.MustMake("readyAfterBoot") != "ok" {
		t.Fatal("expected retry Boot to succeed")
	}
}

// ── Shutdown：幂等、panic 隔离、重入不死锁 ─────────────────────────────

func TestShutdown_IdempotentPanicIsolationAndReentrant(t *testing.T) {
	app := NewApplication(".")
	var mu sync.Mutex
	var order []string

	app.OnShutdown(func() {
		mu.Lock()
		order = append(order, "first")
		mu.Unlock()
	})
	app.OnShutdown(func() { panic("boom in shutdown hook") })
	app.OnShutdown(func() {
		// 重入 Shutdown（类似 GUI 关闭回调），不应死锁也不应重复执行
		app.Shutdown()
		mu.Lock()
		order = append(order, "third")
		mu.Unlock()
	})

	runWithTimeout(t, 3*time.Second, func() {
		var wg sync.WaitGroup
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				app.Shutdown()
			}()
		}
		wg.Wait()
		// 重复调用幂等
		app.Shutdown()
	})

	mu.Lock()
	defer mu.Unlock()
	if len(order) != 2 || order[0] != "third" || order[1] != "first" {
		t.Fatalf("unexpected shutdown hook execution order: %v", order)
	}
}

// ── 性能基准：单例与延迟服务热路径 ───────────────────────────────────

func BenchmarkSingleton_Make(b *testing.B) {
	app := NewApplication(".")
	app.Singleton("svc", func(a Application) (any, error) { return "instance", nil })
	app.MustMake("svc")
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = app.Make("svc")
		}
	})
}

func BenchmarkDeferred_Make_Ready(b *testing.B) {
	dp := &deferredTestProvider{keys: []string{"lazy"}, value: "hello"}
	app := NewApplication(".")
	app.SetProviders([]ServiceProvider{dp})
	app.Boot()
	app.MustMake("lazy")
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = app.Make("lazy")
		}
	})
}
