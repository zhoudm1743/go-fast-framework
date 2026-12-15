package driverkit

import (
	"container/heap"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zhoudm1743/go-fast-framework/contracts"
)

// ── RawScheduler ────────────────────────────────────────────────────────

type delayedRaw struct {
	msg contracts.RawMessage
	due time.Time
}

type rawHeap []delayedRaw

func (h rawHeap) Len() int           { return len(h) }
func (h rawHeap) Less(i, j int) bool { return h[i].due.Before(h[j].due) }
func (h rawHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *rawHeap) Push(x any)        { *h = append(*h, x.(delayedRaw)) }
func (h *rawHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

// RawScheduler RawMessage 进程内延迟调度器。
type RawScheduler struct {
	ctx     context.Context
	ch      chan delayedRaw
	publish func(ctx context.Context, m contracts.RawMessage) error
	onErr   func(m contracts.RawMessage, err error)
}

func NewRawScheduler(ctx context.Context, publish func(ctx context.Context, m contracts.RawMessage) error, onErr func(m contracts.RawMessage, err error)) *RawScheduler {
	return &RawScheduler{
		ctx:     ctx,
		ch:      make(chan delayedRaw, 256),
		publish: publish,
		onErr:   onErr,
	}
}

func (s *RawScheduler) Schedule(m contracts.RawMessage, due time.Time) {
	select {
	case s.ch <- delayedRaw{msg: m, due: due}:
	case <-s.ctx.Done():
	}
}

func (s *RawScheduler) Run() {
	var h rawHeap
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()

	for {
		if len(h) == 0 {
			select {
			case <-s.ctx.Done():
				return
			case item := <-s.ch:
				heap.Push(&h, item)
			}
			continue
		}
		wait := time.Until(h[0].due)
		if wait <= 0 {
			item := heap.Pop(&h).(delayedRaw)
			if err := s.publish(s.ctx, item.msg); err != nil && s.ctx.Err() == nil && s.onErr != nil {
				s.onErr(item.msg, err)
			}
			continue
		}
		timer.Reset(wait)
		select {
		case <-s.ctx.Done():
			return
		case item := <-s.ch:
			heap.Push(&h, item)
		case <-timer.C:
		}
	}
}

// ── PubSubRunner ────────────────────────────────────────────────────────

// Subscription 一个主题处理器及其订阅配置。
type Subscription struct {
	Handler contracts.MessageHandler
	Config  contracts.SubscribeConfig
}

// PubSubRunner 管理订阅注册表与 Run/Close 生命周期，供各驱动复用。
type PubSubRunner struct {
	DefaultRetries int
	Stats          *MessageStatsCounter

	mu          sync.RWMutex
	subs        map[string][]Subscription
	running     bool
	runCtx      context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	OnSubscribe func(topic string)

	primaryUp atomic.Bool
}

func NewPubSubRunner(defaultRetries int) *PubSubRunner {
	if defaultRetries < 0 {
		defaultRetries = 0
	}
	return &PubSubRunner{
		DefaultRetries: defaultRetries,
		subs:           make(map[string][]Subscription),
		Stats:          &MessageStatsCounter{},
	}
}

func (r *PubSubRunner) SetPrimaryUp(up bool) { r.primaryUp.Store(up) }
func (r *PubSubRunner) PrimaryUp() bool      { return r.primaryUp.Load() }

// Context 返回当前 Run 的上下文；未运行时返回 nil。
func (r *PubSubRunner) Context() context.Context {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.runCtx
}

func (r *PubSubRunner) Subscribe(topic string, h contracts.MessageHandler, opts ...contracts.SubOption) {
	cfg := ApplySubOptions(r.DefaultRetries, opts)
	r.mu.Lock()
	r.subs[topic] = append(r.subs[topic], Subscription{Handler: h, Config: cfg})
	r.mu.Unlock()
	if r.OnSubscribe != nil {
		r.OnSubscribe(topic)
	}
}

// Subscriptions 返回当前订阅表的拷贝。
func (r *PubSubRunner) Subscriptions() map[string][]Subscription {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string][]Subscription, len(r.subs))
	for t, list := range r.subs {
		out[t] = append([]Subscription(nil), list...)
	}
	return out
}

// AddWorker 在 Run 期间登记后台协程。
func (r *PubSubRunner) AddWorker(fn func(ctx context.Context)) {
	r.mu.RLock()
	ctx := r.runCtx
	r.mu.RUnlock()
	if ctx == nil {
		return
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		fn(ctx)
	}()
}

var errRunCtxNotSet = errors.New("pubsub: run context not initialized")

// Run 启动消息循环并阻塞直至 ctx 取消或 Close 调用。
func (r *PubSubRunner) Run(ctx context.Context, start func(ctx context.Context, subs map[string][]Subscription) error) error {
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return errors.New("[GoFast] queue: Run 已在运行")
	}
	r.running = true
	runCtx, cancel := context.WithCancel(ctx)
	r.runCtx = runCtx
	r.cancel = cancel
	r.mu.Unlock()

	defer func() {
		cancel()
		r.wg.Wait()
		r.mu.Lock()
		r.running = false
		r.runCtx = nil
		r.cancel = nil
		r.mu.Unlock()
	}()

	if start == nil {
		<-runCtx.Done()
		return nil
	}
	return start(runCtx, r.Subscriptions())
}

// Close 停止消费并等待在途协程退出（受 ctx 超时约束）。
func (r *PubSubRunner) Close(ctx context.Context) error {
	r.mu.Lock()
	cancel := r.cancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
