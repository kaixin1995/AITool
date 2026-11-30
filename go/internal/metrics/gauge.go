// Package metrics 热路径运行指标（原子量，零锁）。
package metrics

import "sync/atomic"

// Gauge 通用在飞计数器；ActivityAt 供闲时内存归还判定。
type Gauge struct {
	count      atomic.Int64
	lastActive atomic.Int64 // UnixMilli
}

// NewGauge 初始化（活动时间置为当前）。
func NewGauge(nowMillis int64) *Gauge {
	g := &Gauge{}
	g.lastActive.Store(nowMillis)
	return g
}

// Inc 进入 +1 并刷新活动时间。
func (g *Gauge) Inc(nowMillis int64) {
	g.lastActive.Store(nowMillis)
	g.count.Add(1)
}

// Dec 退出 -1 并刷新活动时间（防负数兜底）。
func (g *Gauge) Dec(nowMillis int64) {
	g.lastActive.Store(nowMillis)
	if g.count.Add(-1) < 0 {
		g.count.Store(0)
	}
}

// Count 当前在飞数。
func (g *Gauge) Count() int64 { return g.count.Load() }

// IdleMillis 距最近一次活动的毫秒数。
func (g *Gauge) IdleMillis(nowMillis int64) int64 {
	last := g.lastActive.Load()
	if nowMillis <= last {
		return 0
	}
	return nowMillis - last
}
