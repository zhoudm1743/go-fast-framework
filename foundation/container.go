package foundation

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// ErrServiceNotFound 服务未绑定错误哨兵，可用 errors.Is 判断。
var ErrServiceNotFound = errors.New("service not found")

// Container 服务容器接口（IoC）。
type Container interface {
	// Bind 绑定工厂函数，每次 Make 都会调用工厂创建新实例。
	Bind(key string, factory func(app Application) (any, error))
	// Singleton 绑定单例工厂，仅首次 Make 时调用工厂，后续返回缓存实例。
	// 若工厂返回错误，下次 Make 会自动重试（与 sync.Once 不同，不会永久缓存错误）。
	Singleton(key string, factory func(app Application) (any, error))
	// Instance 直接绑定一个已创建的实例到容器。
	Instance(key string, instance any)
	// Make 根据 key 解析服务，返回实例和可能的错误。
	Make(key string) (any, error)
	// MustMake 解析服务，失败时 panic。
	MustMake(key string) any
	// Bound 检查 key 是否已绑定。
	Bound(key string) bool
	// Unbind 移除指定 key 的绑定（测试 / Mock 场景使用）。
	Unbind(key string)
	// Flush 清空所有绑定和缓存（测试用）。
	Flush()
}

// bindingType 绑定类型
type bindingType int

const (
	bindFactory   bindingType = iota // 每次创建新实例
	bindSingleton                    // 首次创建后缓存
	bindInstance                     // 直接绑定实例
)

// singletonValue 已就绪的单例/实例值，用于原子指针无锁读取。
type singletonValue struct {
	v any
}

// binding 单个绑定项
type binding struct {
	typ      bindingType
	factory  func(app Application) (any, error)
	instance atomic.Pointer[singletonValue] // 非 nil 表示实例已就绪，热路径零锁读取

	// singleton 慢路径初始化状态（mu 仅在解析尚未就绪的单例时短暂持有，
	// 绝不持锁执行用户工厂，避免重入死锁与长临界区）。
	mu       sync.Mutex
	ready    chan struct{} // 非 nil 表示当前有 goroutine 正在执行工厂；完成后 close 并置回 nil
	ownerGID uint64
}

// container Container 接口的默认实现。
// bindings 采用写时复制（COW）快照，读取通过 atomic.Pointer 无锁完成，
// 多核高并发 Make 时不会因读写锁计数器产生缓存行争抢。
type container struct {
	mu       sync.Mutex // 串行化绑定写入
	bindings atomic.Pointer[map[string]*binding]
	app      Application // 构造时注入，初始化后不可变

	chainMu   sync.Mutex          // 仅保护慢路径的 goroutine 解析链（循环依赖检测）
	resolving map[uint64][]string // gid → 当前正在初始化的 key 链
}

// newContainer 创建一个空容器。app 在构造时注入以保证线程安全。
func newContainer(app Application) *container {
	return &container{
		app:       app,
		resolving: make(map[uint64][]string),
	}
}

func (c *container) Bind(key string, factory func(app Application) (any, error)) {
	c.updateBindings(func(m map[string]*binding) {
		m[key] = &binding{typ: bindFactory, factory: factory}
	})
}

func (c *container) Singleton(key string, factory func(app Application) (any, error)) {
	c.updateBindings(func(m map[string]*binding) {
		m[key] = &binding{typ: bindSingleton, factory: factory}
	})
}

func (c *container) Instance(key string, instance any) {
	b := &binding{typ: bindInstance}
	b.instance.Store(&singletonValue{v: instance})
	c.updateBindings(func(m map[string]*binding) {
		m[key] = b
	})
}

func (c *container) updateBindings(fn func(map[string]*binding)) {
	c.mu.Lock()
	defer c.mu.Unlock()

	old := c.bindings.Load()
	size := 1
	if old != nil {
		size = len(*old) + 1
	}
	next := make(map[string]*binding, size)
	if old != nil {
		for k, b := range *old {
			next[k] = b
		}
	}
	fn(next)
	c.bindings.Store(&next)
}

func (c *container) Make(key string) (any, error) {
	m := c.bindings.Load()
	if m == nil {
		return nil, fmt.Errorf("[GoFast] %w: %s", ErrServiceNotFound, key)
	}
	b, ok := (*m)[key]
	if !ok {
		return nil, fmt.Errorf("[GoFast] %w: %s", ErrServiceNotFound, key)
	}

	switch b.typ {
	case bindInstance:
		if box := b.instance.Load(); box != nil {
			return box.v, nil
		}
		return nil, fmt.Errorf("[GoFast] instance %q is nil", key)

	case bindFactory:
		return b.factory(c.app)

	case bindSingleton:
		return c.makeSingleton(key, b)

	default:
		return nil, fmt.Errorf("[GoFast] unknown binding type for key: %s", key)
	}
}

// makeSingleton 单例慢路径解析：支持并发单飞（同一时刻仅一个 goroutine 执行工厂）、
// 失败后重试，以及同 goroutine 循环依赖检测（返回明确依赖链错误而非死锁）。
func (c *container) makeSingleton(key string, b *binding) (any, error) {
	for {
		// 热路径无锁快速返回
		if box := b.instance.Load(); box != nil {
			return box.v, nil
		}

		gid := goroutineID()
		c.chainMu.Lock()
		chain := c.resolving[gid]
		for _, k := range chain {
			if k == key {
				full := make([]string, 0, len(chain)+1)
				full = append(full, chain...)
				full = append(full, key)
				c.chainMu.Unlock()
				return nil, fmt.Errorf("[GoFast] circular dependency detected: %s", strings.Join(full, " -> "))
			}
		}
		c.chainMu.Unlock()

		b.mu.Lock()
		if box := b.instance.Load(); box != nil {
			b.mu.Unlock()
			return box.v, nil
		}
		if b.ready != nil {
			done := b.ready
			b.mu.Unlock()
			<-done
			// 唤醒后若前一次工厂成功则下次循环无锁返回；若失败则由后续循环竞争重试
			continue
		}

		// 当前 goroutine 成为本次工厂初始化执行者
		done := make(chan struct{})
		b.ready = done
		b.ownerGID = gid
		b.mu.Unlock()

		c.pushChain(gid, key)

		var inst any
		var err error
		func() {
			defer func() {
				r := recover()
				c.popChain(gid)

				b.mu.Lock()
				b.ready = nil
				b.ownerGID = 0
				if r == nil && err == nil {
					b.instance.Store(&singletonValue{v: inst})
				}
				close(done)
				b.mu.Unlock()

				if r != nil {
					panic(r)
				}
			}()
			inst, err = b.factory(c.app)
		}()

		if err != nil {
			return nil, fmt.Errorf("[GoFast] singleton %q init failed: %w", key, err)
		}
		return inst, nil
	}
}

func (c *container) pushChain(gid uint64, key string) {
	c.chainMu.Lock()
	c.resolving[gid] = append(c.resolving[gid], key)
	c.chainMu.Unlock()
}

func (c *container) popChain(gid uint64) {
	c.chainMu.Lock()
	stack := c.resolving[gid]
	if len(stack) <= 1 {
		delete(c.resolving, gid)
	} else {
		c.resolving[gid] = stack[:len(stack)-1]
	}
	c.chainMu.Unlock()
}

func (c *container) MustMake(key string) any {
	instance, err := c.Make(key)
	if err != nil {
		panic(err)
	}
	return instance
}

func (c *container) Bound(key string) bool {
	m := c.bindings.Load()
	if m == nil {
		return false
	}
	_, ok := (*m)[key]
	return ok
}

func (c *container) Unbind(key string) {
	c.updateBindings(func(m map[string]*binding) {
		delete(m, key)
	})
}

func (c *container) Flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bindings.Store(&map[string]*binding{})
}

// goroutineID 获取当前 goroutine ID（读取 runtime 栈头）。
// 仅在慢路径（未就绪单例、延迟 Provider 初始化、Boot/Shutdown 并发控制）调用，
// 不参与已就绪服务的无锁热路径。
func goroutineID() uint64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	fields := bytes.Fields(buf[:n])
	if len(fields) >= 2 {
		id, _ := strconv.ParseUint(string(fields[1]), 10, 64)
		return id
	}
	return 0
}
