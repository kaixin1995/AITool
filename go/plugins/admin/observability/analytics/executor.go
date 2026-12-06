package analytics

import (
	"container/list"
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const (
	MaxCacheEntries = 64
	CacheEntryTTL   = 20 * time.Second
	QueueCapacity   = 4
)

// QueueStatus 后台统计查询状态。
type QueueStatus int

const (
	StatusReady QueueStatus = iota
	StatusPending
	StatusQueueFull
)

type cacheEntry struct {
	key       string
	val       any
	expiresAt time.Time
}

type jobState struct {
	done chan struct{}
	res  any
	err  error
}

type queuedJob struct {
	key    string
	worker func(ctx context.Context) (any, error)
	state  *jobState
}

// BackgroundExecutor 单消费者有界统计查询队列（4 槽队列 + 64 条 / 20s TTL LRU 缓存 + 在途合并）。
type BackgroundExecutor struct {
	mu       sync.Mutex
	lru      *list.List
	items    map[string]*list.Element
	inflight map[string]*jobState
	version  atomic.Int64
	Now      func() time.Time

	queue  chan queuedJob
	cancel context.CancelFunc
	wg     sync.WaitGroup
	closed atomic.Bool
}

// NewBackgroundExecutor 创建并启动单消费者后台统计查询器。
func NewBackgroundExecutor() *BackgroundExecutor {
	ctx, cancel := context.WithCancel(context.Background())
	e := &BackgroundExecutor{
		lru:      list.New(),
		items:    map[string]*list.Element{},
		inflight: map[string]*jobState{},
		Now:      func() time.Time { return time.Now().UTC() },
		queue:    make(chan queuedJob, QueueCapacity),
		cancel:   cancel,
	}
	e.wg.Add(1)
	go e.runLoop(ctx)
	return e
}

func (e *BackgroundExecutor) nowUTC() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

// InvalidateAll 使全部缓存统计条目逻辑失效。
func (e *BackgroundExecutor) InvalidateAll() {
	e.version.Add(1)
	e.mu.Lock()
	e.lru.Init()
	e.items = map[string]*list.Element{}
	e.mu.Unlock()
}

// PurgeExpired 主动驱逐已过 TTL 的统计图表缓存（供空闲期回收内存）。
func (e *BackgroundExecutor) PurgeExpired() {
	if e == nil {
		return
	}
	now := e.nowUTC()
	e.mu.Lock()
	defer e.mu.Unlock()
	for el := e.lru.Back(); el != nil; {
		prev := el.Prev()
		ent := el.Value.(*cacheEntry)
		if !now.Before(ent.expiresAt) {
			e.lru.Remove(el)
			delete(e.items, ent.key)
		}
		el = prev
	}
}

// EnqueueOrGet 查询缓存，或复用在途任务，否则入有界队列并在 waitBudget 内等待完成。
func (e *BackgroundExecutor) EnqueueOrGet(
	ctx context.Context,
	cacheKey string,
	worker func(ctx context.Context) (any, error),
	waitBudget time.Duration,
) (QueueStatus, any, error) {
	vKey := cacheKey + "|v:" + strconvFormatInt(e.version.Load())
	if cached, ok := e.getCached(vKey); ok {
		return StatusReady, cached, nil
	}

	e.mu.Lock()
	st, exists := e.inflight[vKey]
	if !exists {
		if e.closed.Load() {
			e.mu.Unlock()
			return StatusQueueFull, nil, nil
		}
		st = &jobState{done: make(chan struct{})}
		job := queuedJob{key: vKey, worker: worker, state: st}
		select {
		case e.queue <- job:
			e.inflight[vKey] = st
		default:
			e.mu.Unlock()
			return StatusQueueFull, nil, nil
		}
	}
	e.mu.Unlock()

	if waitBudget <= 0 {
		return StatusPending, nil, nil
	}

	timer := time.NewTimer(waitBudget)
	defer timer.Stop()
	select {
	case <-st.done:
		if st.err != nil {
			return StatusPending, nil, st.err
		}
		return StatusReady, st.res, nil
	case <-timer.C:
		return StatusPending, nil, nil
	case <-ctx.Done():
		return StatusPending, nil, ctx.Err()
	}
}

func (e *BackgroundExecutor) getCached(key string) (any, bool) {
	now := e.nowUTC()
	e.mu.Lock()
	defer e.mu.Unlock()
	el, ok := e.items[key]
	if !ok {
		return nil, false
	}
	ent := el.Value.(*cacheEntry)
	if !now.Before(ent.expiresAt) {
		e.lru.Remove(el)
		delete(e.items, key)
		return nil, false
	}
	e.lru.MoveToFront(el)
	return ent.val, true
}

func (e *BackgroundExecutor) setCached(key string, val any) {
	now := e.nowUTC()
	e.mu.Lock()
	defer e.mu.Unlock()
	if el, ok := e.items[key]; ok {
		ent := el.Value.(*cacheEntry)
		ent.val = val
		ent.expiresAt = now.Add(CacheEntryTTL)
		e.lru.MoveToFront(el)
		return
	}
	for e.lru.Len() >= MaxCacheEntries {
		back := e.lru.Back()
		if back == nil {
			break
		}
		e.lru.Remove(back)
		delete(e.items, back.Value.(*cacheEntry).key)
	}
	el := e.lru.PushFront(&cacheEntry{key: key, val: val, expiresAt: now.Add(CacheEntryTTL)})
	e.items[key] = el
}

func (e *BackgroundExecutor) runLoop(ctx context.Context) {
	defer e.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case job, ok := <-e.queue:
			if !ok {
				return
			}
			res, err := job.worker(ctx)
			if err == nil && res != nil {
				e.setCached(job.key, res)
			}
			job.state.res = res
			job.state.err = err
			close(job.state.done)

			e.mu.Lock()
			delete(e.inflight, job.key)
			e.mu.Unlock()
		}
	}
}

// Close 停止后台消费者。
func (e *BackgroundExecutor) Close() {
	if e.closed.CompareAndSwap(false, true) {
		e.cancel()
		e.wg.Wait()
	}
}

func strconvFormatInt(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := v < 0
	if neg {
		v = -v
	}
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
