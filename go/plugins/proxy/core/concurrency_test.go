package proxycore

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSkipOnFullImmediately(t *testing.T) {
	l := NewConcurrencyLimiter()
	r1 := l.Acquire(context.Background(), "k|model", 1, ModeSkipOnFull, time.Second)
	if !r1.Acquired {
		t.Fatal("首个应获得")
	}
	r2 := l.Acquire(context.Background(), "k|model", 1, ModeSkipOnFull, time.Second)
	if r2.Acquired {
		t.Fatal("打满应立即跳过")
	}
	r1.Release()
	if len(l.ListActive()) != 0 {
		t.Fatal("释放后应无活跃")
	}
}

func TestWaitForSlotQueuesAndTimesOut(t *testing.T) {
	l := NewConcurrencyLimiter()
	r1 := l.Acquire(context.Background(), "k|m", 1, ModeWaitForSlot, time.Second)
	if !r1.Acquired {
		t.Fatal("首个应获得")
	}
	// 排队超时
	start := time.Now()
	r2 := l.Acquire(context.Background(), "k|m", 1, ModeWaitForSlot, 50*time.Millisecond)
	if r2.Acquired || time.Since(start) < 40*time.Millisecond {
		t.Fatal("应排队超时")
	}
	// 释放后排队者获得移交
	var got atomic.Bool
	done := make(chan *AcquireResult, 1)
	go func() {
		done <- l.Acquire(context.Background(), "k|m", 1, ModeWaitForSlot, time.Second)
	}()
	time.Sleep(20 * time.Millisecond) // 确保已入队
	r1.Release()
	r3 := <-done
	if !r3.Acquired {
		t.Fatal("释放后排队者应获得移交")
	}
	r3.Release()
	// 全部释放后归零
	time.Sleep(10 * time.Millisecond)
	if len(l.ListActive()) != 0 {
		t.Fatalf("应无活跃状态: %+v", l.ListActive())
	}
}

func TestReleaseIdempotentAndConcurrent(t *testing.T) {
	l := NewConcurrencyLimiter()
	r := l.Acquire(context.Background(), "k|m", 2, ModeSkipOnFull, 0)
	r.Release()
	r.Release() // 幂等
	r.Release()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				res := l.Acquire(context.Background(), "k|m", 2, ModeSkipOnFull, 0)
				res.Release()
			}
		}()
	}
	wg.Wait()
	if len(l.ListActive()) != 0 {
		t.Fatalf("并发后应无活跃: %+v", l.ListActive())
	}
}

// WaitForSlot 取消语义：ctx 取消不占槽。
func TestWaitForSlotCancel(t *testing.T) {
	l := NewConcurrencyLimiter()
	r1 := l.Acquire(context.Background(), "k|m", 1, ModeWaitForSlot, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *AcquireResult, 1)
	go func() {
		done <- l.Acquire(ctx, "k|m", 1, ModeWaitForSlot, time.Second)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	res := <-done
	if res.Acquired {
		t.Fatal("取消后不应获得")
	}
	r1.Release()
	if len(l.ListActive()) != 0 {
		t.Fatalf("取消竞态不应留脏计数: %+v", l.ListActive())
	}
}
