package kernel

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// EventBus 非阻塞有界异步事件总线。
// Publish 永不阻塞热路径：慢消费者队列满即丢弃并计数（观测项）。
type EventBus struct {
	mu      sync.RWMutex
	subs    []*eventSub
	logger  *slog.Logger
	dropped atomic.Int64
	nextID  atomic.Int64
	closed  atomic.Bool
	wg      sync.WaitGroup
}

type eventSub struct {
	id      int64
	topics  map[string]struct{}
	handler pluginsdk.EventHandler
	ch      chan pluginsdk.Event
	done    chan struct{}
	once    sync.Once
}

const eventQueueSize = 256

func newEventBus(logger *slog.Logger) *EventBus {
	return &EventBus{logger: logger}
}

// Subscribe 订阅主题集合；返回退订函数（幂等）。
func (b *EventBus) Subscribe(topics []string, handler pluginsdk.EventHandler) func() {
	sub := &eventSub{
		id:      b.nextID.Add(1),
		topics:  make(map[string]struct{}, len(topics)),
		handler: handler,
		ch:      make(chan pluginsdk.Event, eventQueueSize),
		done:    make(chan struct{}),
	}
	for _, t := range topics {
		sub.topics[t] = struct{}{}
	}
	b.mu.Lock()
	b.subs = append(b.subs, sub)
	b.mu.Unlock()

	b.wg.Add(1)
	go b.dispatch(sub)

	return func() { b.unsubscribe(sub) }
}

func (b *EventBus) unsubscribe(sub *eventSub) {
	b.mu.Lock()
	for i, s := range b.subs {
		if s.id == sub.id {
			b.subs = append(b.subs[:i], b.subs[i+1:]...)
			break
		}
	}
	b.mu.Unlock()
	sub.once.Do(func() { close(sub.done) })
}

// dispatch 单订阅者单 goroutine，保序消费自身队列；通过 done 信号关闭而永不 close(ch)，避免并发 Publish panic。
func (b *EventBus) dispatch(sub *eventSub) {
	defer b.wg.Done()
	runHandler := func(evt pluginsdk.Event) {
		defer func() {
			if r := recover(); r != nil && b.logger != nil {
				b.logger.Error("kernel: 事件处理器 panic", "topic", evt.Topic, "panic", r)
			}
		}()
		_ = sub.handler(context.Background(), evt)
	}
	for {
		select {
		case evt := <-sub.ch:
			runHandler(evt)
		case <-sub.done:
			for {
				select {
				case evt := <-sub.ch:
					runHandler(evt)
				default:
					return
				}
			}
		}
	}
}

// Publish 发布事件（topic 匹配任一订阅主题即投递）。队列满丢弃计数，绝不阻塞。
func (b *EventBus) Publish(topic string, payload any) {
	if b.closed.Load() {
		return
	}
	evt := pluginsdk.Event{Topic: topic, Time: nowUTC(), Payload: payload}
	b.mu.RLock()
	matched := make([]*eventSub, 0, len(b.subs))
	for _, s := range b.subs {
		if _, ok := s.topics[topic]; ok {
			matched = append(matched, s)
		}
	}
	b.mu.RUnlock()
	for _, s := range matched {
		select {
		case <-s.done:
		case s.ch <- evt:
		default:
			b.dropped.Add(1)
			if b.logger != nil {
				b.logger.Warn("kernel: 事件队列已满丢弃", "topic", topic, "subscriber", s.id, "dropped_total", b.dropped.Load())
			}
		}
	}
}

// Dropped 累计丢弃数（观测）。
func (b *EventBus) Dropped() int64 { return b.dropped.Load() }

// Close 关闭总线并等待全部派发 goroutine 退出。
func (b *EventBus) Close() {
	if b.closed.Swap(true) {
		return
	}
	b.mu.Lock()
	subs := b.subs
	b.subs = nil
	b.mu.Unlock()
	for _, s := range subs {
		s.once.Do(func() { close(s.done) })
	}
	b.wg.Wait()
}
