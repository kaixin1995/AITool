package proxycore

// ConcurrencyLimiter 模型并发限流（G3.2，对齐 .NET ModelConcurrencyLimiter）：
// 键 = siteKeyId|siteId + "|" + siteModel；SkipOnFull 立即跳过 / WaitForSlot
// FIFO 排队等待释放或超时；槽位释放幂等；空闲状态回收防字典增长。

import (
	"container/list"
	"context"
	"sync"
	"time"
)

// AcquireMode 获取模式（对齐 SystemRuntimeSettings.ConcurrencyMode）。
type AcquireMode int

const (
	ModeSkipOnFull  AcquireMode = 0
	ModeWaitForSlot AcquireMode = 1
)

// AcquireResult 槽位结果（Release 幂等；Acquired=false 时 Release 为空操作）。
type AcquireResult struct {
	Acquired bool
	release  func()
	once     sync.Once
}

// Release 释放槽位（幂等，可安全多次调用）。
func (r *AcquireResult) Release() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		if r.release != nil {
			r.release()
		}
	})
}

type waiter struct {
	ch chan struct{}
	el *list.Element
}

type limiterState struct {
	active     int
	max        int
	queue      *list.List // []*waiter FIFO
	lastSeenAt time.Time
}

// ConcurrencyLimiter 站点+模型维度并发闸门。
type ConcurrencyLimiter struct {
	mu     sync.Mutex
	states map[string]*limiterState
}

// NewConcurrencyLimiter 构造。
func NewConcurrencyLimiter() *ConcurrencyLimiter {
	return &ConcurrencyLimiter{states: map[string]*limiterState{}}
}

// Acquire 获取槽位；maxConcurrency<=0 = 不限（直接 acquired）。
func (l *ConcurrencyLimiter) Acquire(ctx context.Context, key string, maxConcurrency int, mode AcquireMode, queueTimeout time.Duration) *AcquireResult {
	if maxConcurrency <= 0 {
		return &AcquireResult{Acquired: true}
	}
	l.mu.Lock()
	st := l.states[key]
	if st == nil {
		st = &limiterState{max: maxConcurrency, queue: list.New()}
		l.states[key] = st
	}
	// 运行时改限：max 取新值
	st.max = maxConcurrency
	st.lastSeenAt = time.Now()
	if st.active < st.max {
		st.active++
		l.mu.Unlock()
		return &AcquireResult{Acquired: true, release: func() { l.release(key) }}
	}
	if mode == ModeSkipOnFull {
		l.gcStateLocked(key, st)
		l.mu.Unlock()
		return &AcquireResult{Acquired: false}
	}
	// WaitForSlot：入队
	w := &waiter{ch: make(chan struct{}, 1)}
	w.el = st.queue.PushBack(w)
	l.mu.Unlock()

	timer := time.NewTimer(queueTimeout)
	defer timer.Stop()
	select {
	case <-w.ch: // 获得移交的槽位
		return &AcquireResult{Acquired: true, release: func() { l.release(key) }}
	case <-ctx.Done():
		l.cancelWait(key, w)
		return &AcquireResult{Acquired: false}
	case <-timer.C:
		l.cancelWait(key, w)
		return &AcquireResult{Acquired: false}
	}
}

// release 释放（幂等由 AcquireResult.once 保证；移交场景防双计）。
func (l *ConcurrencyLimiter) release(key string) {
	l.mu.Lock()
	st := l.states[key]
	if st == nil {
		l.mu.Unlock()
		return
	}
	st.lastSeenAt = time.Now()
	// 优先移交排队者
	for st.queue.Len() > 0 {
		front := st.queue.Front()
		st.queue.Remove(front)
		w := front.Value.(*waiter)
		w.el = nil
		select {
		case w.ch <- struct{}{}: // 移交成功：active 不变
			l.mu.Unlock()
			return
		default:
			// 等待者已超时/取消：继续下一个
		}
	}
	if st.active > 0 {
		st.active--
	}
	l.gcStateLocked(key, st)
	l.mu.Unlock()
}

// cancelWait 等待者退出队列（若已被移交则顺延移交给下一个排队者，无排队者再抵消 active 计数并回收）。
func (l *ConcurrencyLimiter) cancelWait(key string, w *waiter) {
	l.mu.Lock()
	st := l.states[key]
	if st != nil && w.el != nil {
		st.queue.Remove(w.el)
		w.el = nil
	}
	// 移交竞态：chan 里已有信号 → 顺延移交下一个排队者或释放并回收状态。
	select {
	case <-w.ch:
		if st != nil {
			handedOff := false
			for st.queue.Len() > 0 {
				front := st.queue.Front()
				st.queue.Remove(front)
				next := front.Value.(*waiter)
				next.el = nil
				select {
				case next.ch <- struct{}{}:
					handedOff = true
				default:
				}
				if handedOff {
					break
				}
			}
			if !handedOff && st.active > 0 {
				st.active--
			}
			st.lastSeenAt = time.Now()
			l.gcStateLocked(key, st)
		}
	default:
		if st != nil {
			l.gcStateLocked(key, st)
		}
	}
	l.mu.Unlock()
}

// gcStateLocked 空闲状态回收（无活跃无排队）。
func (l *ConcurrencyLimiter) gcStateLocked(key string, st *limiterState) {
	if st.active == 0 && st.queue.Len() == 0 {
		delete(l.states, key)
	}
}

// ListActive 面板观测（活跃+排队）。
type ActiveEntry struct {
	Key         string
	ActiveCount int
	Max         int
	QueueCount  int
	LastSeenAt  time.Time
}

func (l *ConcurrencyLimiter) ListActive() []ActiveEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []ActiveEntry{}
	for k, st := range l.states {
		if st.active > 0 || st.queue.Len() > 0 {
			out = append(out, ActiveEntry{Key: k, ActiveCount: st.active, Max: st.max, QueueCount: st.queue.Len(), LastSeenAt: st.lastSeenAt})
		}
	}
	return out
}
