package foundation

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/zhoudm1743/go-fast-framework/contracts"
)

const Version = "1.8.0"

// Application 应用实例接口，嵌入 Container。
type Application interface {
	Container

	// Boot 按声明顺序依次执行所有 Provider 的 Register，然后依次执行 Boot。
	// 多次调用安全（幂等），并发调用会阻塞等待首次引导完成；引导失败时 panic。
	Boot()
	// SetProviders 设置服务提供者列表（应在 Boot 之前调用）。
	SetProviders(providers []ServiceProvider)
	// BasePath 返回应用根目录；传入子路径时拼接返回。
	BasePath(path ...string) string
	// StoragePath 返回 storage 目录；传入子路径时拼接返回。
	StoragePath(path ...string) string
	// Version 返回框架版本号。
	Version() string
	// IsBooted 是否已完成引导（仅所有即时 Provider Boot 成功后返回 true）。
	IsBooted() bool
	// Shutdown 优雅关闭，按注册逆序执行 shutdown hooks（幂等，可重复调用）。
	Shutdown()
	// OnShutdown 注册关闭回调。
	OnShutdown(hook func())

	// ── 类型化服务快捷访问 ────────────────────────────────────────
	// 以下方法是对 MustMake + 类型断言的封装，专为插件开发者提供，
	// 避免在 Boot 中反复写 app.MustMake("config").(contracts.Config)。

	// Config 获取配置服务（等同于 MustMake("config").(contracts.Config)）。
	Config() contracts.Config
	// Log 获取日志服务（等同于 MustMake("log").(contracts.Log)）。
	Log() contracts.Log
	// Cache 获取缓存服务（等同于 MustMake("cache").(contracts.Cache)）。
	Cache() contracts.Cache
	// DB 获取数据库管理器（等同于 MustMake("db").(contracts.DB)）。
	DB() contracts.DB
	// Route 获取 HTTP 路由服务（等同于 MustMake("route").(contracts.Route)）。
	Route() contracts.Route
	// Storage 获取文件存储服务（等同于 MustMake("storage").(contracts.Storage)）。
	Storage() contracts.Storage
	// Fast 获取控制台服务（等同于 MustMake("fast").(contracts.Fast)）。
	Fast() contracts.Fast
	// Validator 获取验证服务（等同于 MustMake("validator").(contracts.Validation)）。
	Validator() contracts.Validation
	// Process 获取进程管理服务（等同于 MustMake("process").(contracts.Process)）。
	Process() contracts.Process
	// Mock 获取 Mock 管理服务（等同于 MustMake("mock").(contracts.MockManager)）。
	Mock() contracts.MockManager
	// Gate 获取授权服务（等同于 MustMake("gate").(contracts.Gate)）。
	Gate() contracts.Gate
}

// deferredEntry 延迟服务提供者初始化状态。
// ready 用原子变量保证热路径零锁；慢路径用互斥锁 + done channel 实现并发单飞、
// 失败可重试，以及同 Provider 内部重入解析时的防死锁。
type deferredEntry struct {
	provider DeferredProvider
	ready    atomic.Bool // 完整初始化成功，供无锁快速检查

	mu         sync.Mutex
	registered bool // Register 已成功执行
	booting    bool // 当前有 goroutine 正在执行初始化
	ownerGID   uint64
	done       chan struct{}
	lastErr    error
}

// application Application 接口的默认实现
type application struct {
	*container
	basePath  string
	mu        sync.Mutex // 保护 providers、Boot/Shutdown 状态转换与 shutdownHooks
	providers []ServiceProvider

	bootOK   atomic.Bool // 完整引导成功标志（IsBooted 读取，零锁）
	booting  bool
	bootGID  uint64
	bootDone chan struct{}
	bootErr  error

	deferredMap atomic.Pointer[map[string]*deferredEntry] // 写时复制 + 原子读，Make/Bound 零锁查询

	shutdownHooks    []func()
	shuttingDown     bool
	shutdownComplete bool
	shutdownGID      uint64
	shutdownDone     chan struct{}
}

// NewApplication 创建一个新的 Application 实例。
// basePath 为应用根目录（通常为 "."）。
func NewApplication(basePath string) Application {
	app := &application{
		basePath: basePath,
	}
	c := newContainer(app)
	app.container = c
	app.deferredMap.Store(&map[string]*deferredEntry{})
	// 把 app 自己也注册到容器，方便 facades.App() 之外的场景使用
	app.Instance("app", app)
	return app
}

func (a *application) SetProviders(providers []ServiceProvider) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.providers = providers
}

// AppSetter 由 facades 包在 init() 中注入，Boot() 阶段自动调用。
// 避免 foundation 直接 import facades 产生循环依赖。
var AppSetter func(Application)

func (a *application) Boot() {
	gid := goroutineID()
	for {
		a.mu.Lock()
		if a.bootOK.Load() {
			a.mu.Unlock()
			return
		}
		if a.booting {
			if a.bootGID == gid {
				// Provider 内部重入调用 app.Boot()，直接返回避免等待自身死锁
				a.mu.Unlock()
				return
			}
			done := a.bootDone
			a.mu.Unlock()
			<-done
			a.mu.Lock()
			err := a.bootErr
			a.mu.Unlock()
			if err != nil {
				panic(err)
			}
			continue
		}

		// 当前 goroutine 负责执行引导；bootOK 仅在全部成功后置位
		a.booting = true
		a.bootGID = gid
		a.bootErr = nil
		done := make(chan struct{})
		a.bootDone = done
		a.mu.Unlock()

		a.runBootPhases(done)
		return
	}
}

func (a *application) runBootPhases(done chan struct{}) {
	var bootErr error
	defer func() {
		r := recover()
		if r != nil {
			if e, ok := r.(error); ok {
				bootErr = e
			} else {
				bootErr = fmt.Errorf("%v", r)
			}
		}

		a.mu.Lock()
		a.booting = false
		a.bootGID = 0
		a.bootErr = bootErr
		if bootErr == nil {
			a.bootOK.Store(true)
		}
		close(done)
		a.mu.Unlock()

		// 保留原失败即 panic 语义（并发等待者也会收到同一错误 panic）
		if r != nil {
			panic(r)
		}
	}()

	if AppSetter != nil {
		AppSetter(a)
	}

	a.mu.Lock()
	providers := make([]ServiceProvider, len(a.providers))
	copy(providers, a.providers)
	a.mu.Unlock()

	deferredTable := make(map[string]*deferredEntry)
	var immediate []ServiceProvider
	for _, p := range providers {
		if dp, ok := p.(DeferredProvider); ok {
			entry := &deferredEntry{provider: dp}
			for _, key := range dp.DeferredServices() {
				deferredTable[key] = entry
			}
		} else {
			immediate = append(immediate, p)
		}
	}
	a.deferredMap.Store(&deferredTable)

	// 收集所有 provider（含 deferred）的 ConfigDefaults
	var configProviders []ConfigProvider
	for _, p := range providers {
		if cp, ok := p.(ConfigProvider); ok {
			configProviders = append(configProviders, cp)
		}
	}

	// Phase 1: Register 所有即时 Provider
	for _, p := range immediate {
		p.Register(a)
	}

	// Phase 1.5: 将各 ConfigProvider 声明的默认值写入 Config 服务
	// （包含 deferred provider 的默认配置，确保无论是否延迟加载，默认值都能生效）
	if len(configProviders) > 0 && a.Bound("config") {
		cfg := a.MustMake("config").(contracts.Config)
		for _, cp := range configProviders {
			cfg.SetDefaults(cp.ConfigDefaults())
		}
	}

	// Phase 2: Boot 所有即时 Provider
	for _, p := range immediate {
		if err := p.Boot(a); err != nil {
			panic(fmt.Errorf("[GoFast] boot provider %T failed: %w", p, err))
		}
	}

	// Phase 3: 自动执行 DBMigrator（如果 db 服务可用）
	if a.Bound("db") {
		db := a.MustMake("db").(contracts.DB)
		for _, p := range immediate {
			if m, ok := p.(DBMigrator); ok {
				if err := m.MigrateDB(db); err != nil {
					panic(fmt.Errorf("[GoFast] migrate provider %T (db) failed: %w", p, err))
				}
			}
		}
	}

	// Phase 4: 自动执行 RouteRegistrar（如果 route 服务可用）
	if a.Bound("route") {
		r := a.MustMake("route").(contracts.Route)
		for _, p := range immediate {
			if rr, ok := p.(RouteRegistrar); ok {
				rr.RegisterRoutes(r)
			}
		}
	}
}

// bootDeferredIfNeeded 在首次 Make 延迟服务时触发其 Provider 的 Register + Boot。
// 并发单飞、失败可重试（错误通过返回值传递，不在 Make 中直接 panic）。
func (a *application) bootDeferredIfNeeded(key string) error {
	table := a.deferredMap.Load()
	if table == nil {
		return nil
	}
	entry, ok := (*table)[key]
	if !ok {
		return nil
	}
	// 热路径：已初始化完成则零锁直接返回
	if entry.ready.Load() {
		return nil
	}

	gid := goroutineID()
	for {
		entry.mu.Lock()
		if entry.ready.Load() {
			entry.mu.Unlock()
			return nil
		}
		// 同一延迟 Provider 的 Register/Boot 内部解析自己声明的其他 key：
		// Register 已完成绑定，直接放行交给容器解析，避免等待自身死锁。
		if entry.booting && entry.ownerGID == gid {
			entry.mu.Unlock()
			return nil
		}
		if entry.booting {
			done := entry.done
			entry.mu.Unlock()
			<-done

			entry.mu.Lock()
			ready := entry.ready.Load()
			err := entry.lastErr
			entry.mu.Unlock()
			if ready {
				return nil
			}
			if err != nil {
				return err
			}
			continue
		}

		entry.booting = true
		entry.ownerGID = gid
		done := make(chan struct{})
		entry.done = done
		entry.lastErr = nil
		entry.mu.Unlock()

		err := a.runDeferredInit(entry)

		entry.mu.Lock()
		entry.lastErr = err
		entry.booting = false
		entry.ownerGID = 0
		if err == nil {
			entry.ready.Store(true)
		}
		close(done)
		entry.mu.Unlock()
		return err
	}
}

func (a *application) runDeferredInit(entry *deferredEntry) (err error) {
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(error); ok {
				err = fmt.Errorf("[GoFast] deferred provider %T failed: %w", entry.provider, e)
			} else {
				err = fmt.Errorf("[GoFast] deferred provider %T failed: %v", entry.provider, r)
			}
		}
	}()

	entry.mu.Lock()
	needRegister := !entry.registered
	entry.mu.Unlock()

	if needRegister {
		entry.provider.Register(a)
		entry.mu.Lock()
		entry.registered = true
		entry.mu.Unlock()
	}
	if err := entry.provider.Boot(a); err != nil {
		return fmt.Errorf("[GoFast] deferred provider %T boot failed: %w", entry.provider, err)
	}

	a.runDeferredLifecycleHooks(entry.provider)
	return nil
}

// runDeferredLifecycleHooks 对延迟初始化的 Provider 执行可选接口检测。
// 在 Provider 完成 Register+Boot 后由 bootDeferredIfNeeded 内部调用。
func (a *application) runDeferredLifecycleHooks(p ServiceProvider) {
	if a.Bound("db") {
		if m, ok := p.(DBMigrator); ok {
			db := a.MustMake("db").(contracts.DB)
			if err := m.MigrateDB(db); err != nil {
				panic(fmt.Errorf("[GoFast] deferred migrate provider %T (db) failed: %w", p, err))
			}
		}
	}
	if a.Bound("route") {
		if rr, ok := p.(RouteRegistrar); ok {
			r := a.MustMake("route").(contracts.Route)
			rr.RegisterRoutes(r)
		}
	}
}

// Make 解析服务。若 key 属于延迟 Provider，则先触发其初始化。
// 延迟 Provider 初始化失败时返回错误而不 panic；MustMake 才将错误转为 panic。
func (a *application) Make(key string) (any, error) {
	if err := a.bootDeferredIfNeeded(key); err != nil {
		return nil, err
	}
	return a.container.Make(key)
}

// MustMake 解析服务，失败时 panic。
func (a *application) MustMake(key string) any {
	v, err := a.Make(key)
	if err != nil {
		panic(err)
	}
	return v
}

// Bound 检查 key 是否已绑定或由延迟 Provider 声明。
func (a *application) Bound(key string) bool {
	table := a.deferredMap.Load()
	if table != nil {
		if _, deferred := (*table)[key]; deferred {
			return true
		}
	}
	return a.container.Bound(key)
}

// Flush 清空所有绑定与延迟加载映射（测试用），并重置引导与关闭状态。
func (a *application) Flush() {
	a.mu.Lock()
	empty := map[string]*deferredEntry{}
	a.deferredMap.Store(&empty)
	a.bootOK.Store(false)
	a.booting = false
	a.bootErr = nil
	a.shutdownComplete = false
	a.shuttingDown = false
	a.mu.Unlock()
	a.container.Flush()
}

func (a *application) BasePath(path ...string) string {
	if len(path) == 0 {
		return a.basePath
	}
	return filepath.Join(a.basePath, filepath.Join(path...))
}

func (a *application) StoragePath(path ...string) string {
	base := filepath.Join(a.basePath, "storage")
	if len(path) == 0 {
		return base
	}
	return filepath.Join(base, filepath.Join(path...))
}

func (a *application) Version() string {
	return Version
}

func (a *application) IsBooted() bool {
	return a.bootOK.Load()
}

func (a *application) OnShutdown(hook func()) {
	a.mu.Lock()
	if a.shutdownComplete {
		a.mu.Unlock()
		hook()
		return
	}
	a.shutdownHooks = append(a.shutdownHooks, hook)
	a.mu.Unlock()
}

func (a *application) Shutdown() {
	gid := goroutineID()

	a.mu.Lock()
	if a.shutdownComplete {
		a.mu.Unlock()
		return
	}
	if a.shuttingDown {
		if a.shutdownGID == gid {
			// 某个关闭钩子（或钩子触发的回调）重入 Shutdown，直接返回避免死锁
			a.mu.Unlock()
			return
		}
		done := a.shutdownDone
		a.mu.Unlock()
		<-done
		return
	}

	a.shuttingDown = true
	a.shutdownGID = gid
	done := make(chan struct{})
	a.shutdownDone = done
	hooks := make([]func(), len(a.shutdownHooks))
	copy(hooks, a.shutdownHooks)
	a.shutdownHooks = nil
	a.mu.Unlock()

	// 按注册逆序执行；单个 hook panic 不影响其余清理钩子
	for i := len(hooks) - 1; i >= 0; i-- {
		func(h func()) {
			defer func() {
				if r := recover(); r != nil {
					fmt.Fprintf(os.Stderr, "[GoFast] shutdown hook panic: %v\n", r)
				}
			}()
			h()
		}(hooks[i])
	}

	a.mu.Lock()
	a.shuttingDown = false
	a.shutdownComplete = true
	a.shutdownGID = 0
	close(done)
	a.mu.Unlock()
}

// ── 类型化服务快捷访问 ────────────────────────────────────────────────

func (a *application) Config() contracts.Config {
	return a.MustMake("config").(contracts.Config)
}

func (a *application) Log() contracts.Log {
	return a.MustMake("log").(contracts.Log)
}

func (a *application) Cache() contracts.Cache {
	return a.MustMake("cache").(contracts.Cache)
}

func (a *application) DB() contracts.DB {
	return a.MustMake("db").(contracts.DB)
}

func (a *application) Route() contracts.Route {
	return a.MustMake("route").(contracts.Route)
}

func (a *application) Storage() contracts.Storage {
	return a.MustMake("storage").(contracts.Storage)
}

func (a *application) Fast() contracts.Fast {
	return a.MustMake("fast").(contracts.Fast)
}

func (a *application) Validator() contracts.Validation {
	return a.MustMake("validator").(contracts.Validation)
}

func (a *application) Process() contracts.Process {
	return a.MustMake("process").(contracts.Process)
}

func (a *application) Mock() contracts.MockManager {
	return a.MustMake("mock").(contracts.MockManager)
}

func (a *application) Gate() contracts.Gate {
	return a.MustMake("gate").(contracts.Gate)
}
