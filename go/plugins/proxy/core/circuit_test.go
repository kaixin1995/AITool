package proxycore

import (
	"sync"
	"testing"
	"time"
)

func keyOf(b byte) [16]byte {
	var k [16]byte
	k[0] = b
	return k
}

func TestCircuitThresholdBlocksAndRecovers(t *testing.T) {
	s := NewCircuitStore(30*time.Millisecond, 3)
	k := keyOf(1)
	if s.IsBlocked(k) {
		t.Fatal("初始不应熔断")
	}
	s.Block(k, &CircuitRouteMeta{SiteName: "A"})
	s.Block(k, nil)
	if s.IsBlocked(k) {
		t.Fatal("2 次 < 阈值不应熔断")
	}
	s.Block(k, nil)
	if !s.IsBlocked(k) {
		t.Fatal("第 3 次应熔断")
	}
	// 熔断期间 Block 不再累计
	s.Block(k, nil)
	// 窗口过期自动解除
	time.Sleep(35 * time.Millisecond)
	if s.IsBlocked(k) {
		t.Fatal("窗口过期应解除")
	}
	// 解除后失败计数已过窗口逻辑：再次达阈值重新熔断
	s.Block(k, nil)
	s.Block(k, nil)
	s.Block(k, nil)
	if !s.IsBlocked(k) {
		t.Fatal("重新累计应再次熔断")
	}
	s.Succeed(k)
	if !s.IsBlocked(k) {
		t.Fatal("Succeed 只清计数，熔断窗口未过期应仍 blocked")
	}
}

func TestRestTieredAndQuotaSerialization(t *testing.T) {
	s := NewCircuitStore(0, 3)
	k := keyOf(2)
	future := time.Now().Add(time.Minute)
	s.Rest(k, future, "配额耗尽", nil, RestQuota, "site-1")
	if !s.IsBlocked(k) {
		t.Fatal("Rest 未到期应视为 blocked")
	}
	// 同 owner 更长冷却覆盖
	longer := time.Now().Add(2 * time.Minute)
	s.Rest(k, longer, "更新", nil, RestQuota, "site-1")
	// 不同 owner 独立
	s.Rest(k, time.Now().Add(10*time.Millisecond), "429", nil, RestLimit, "")
	// 短于已有的同 owner Rest：仅更新版本不回退
	s.Rest(k, time.Now().Add(30*time.Second), "短", nil, RestQuota, "site-1")
	snap := s.Snapshot()
	if len(snap) != 1 {
		t.Fatalf("快照应 1 键, got %d", len(snap))
	}
	// 配额恢复令牌：版本栅栏
	tok := s.CaptureQuotaRestToken("site-1")
	s.Rest(keyOf(3), time.Now().Add(time.Minute), "新冷却", nil, RestQuota, "site-1") // 版本推进
	if s.TryRunQuotaRecovery(tok, func() { t.Fatal("版本被超越后不应执行恢复") }) {
		t.Fatal("应返回 false")
	}
	tok2 := s.CaptureQuotaRestToken("site-1")
	if !s.TryRunQuotaRecovery(tok2, func() {}) {
		t.Fatal("未超越应执行恢复")
	}
	if !s.ClearQuotaRest(tok2) {
		t.Fatal("ClearQuotaRest 应成功清理未超越版本的配额 Rest")
	}
	if s.IsBlocked(keyOf(3)) {
		t.Fatal("ClearQuotaRest 后 keyOf(3) 不应继续阻塞")
	}
	// Reset 全清
	s.Reset(k)
	if s.IsBlocked(k) {
		t.Fatal("Reset 后应解除")
	}
}

func TestConcurrentBlockRead(t *testing.T) {
	s := NewCircuitStore(50*time.Millisecond, 2)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(n byte) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				s.Block(keyOf(n), nil)
				_ = s.IsBlocked(keyOf(n))
				_ = s.Snapshot()
			}
		}(byte(i))
	}
	wg.Wait()
}
