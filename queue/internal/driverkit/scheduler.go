package driverkit

import (
	"container/heap"
	"context"
	"time"
)

type delayedPayload struct {
	payload Payload
	due     time.Time
}

type delayedHeap []delayedPayload

func (h delayedHeap) Len() int           { return len(h) }
func (h delayedHeap) Less(i, j int) bool { return h[i].due.Before(h[j].due) }
func (h delayedHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *delayedHeap) Push(x any)        { *h = append(*h, x.(delayedPayload)) }
func (h *delayedHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

// Scheduler 进程内延迟投递调度器：到期后调用 publish 将载荷写回 broker。
// 进程退出时尚未到期投递的载荷不会保留。
type Scheduler struct {
	ctx     context.Context
	ch      chan delayedPayload
	publish func(ctx context.Context, p Payload) error
	onErr   func(p Payload, err error)
}

// NewScheduler 创建调度器；onErr 可为 nil。
func NewScheduler(ctx context.Context, publish func(ctx context.Context, p Payload) error, onErr func(p Payload, err error)) *Scheduler {
	return &Scheduler{
		ctx:     ctx,
		ch:      make(chan delayedPayload, 256),
		publish: publish,
		onErr:   onErr,
	}
}

// Schedule 安排载荷在 due 时间投递；ctx 取消时静默丢弃。
func (s *Scheduler) Schedule(p Payload, due time.Time) {
	select {
	case s.ch <- delayedPayload{payload: p, due: due}:
	case <-s.ctx.Done():
	}
}

// Run 运行调度循环直到 ctx 取消（通常作为独立 goroutine 启动并纳入驱动的 WaitGroup）。
func (s *Scheduler) Run() {
	var h delayedHeap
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
			item := heap.Pop(&h).(delayedPayload)
			if err := s.publish(s.ctx, item.payload); err != nil && s.ctx.Err() == nil && s.onErr != nil {
				s.onErr(item.payload, err)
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
