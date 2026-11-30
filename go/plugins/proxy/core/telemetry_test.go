package proxycore

import (
	"context"
	crand "crypto/rand"
	"path/filepath"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/logging"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

// G3.5 验收：入队→批写→停机排空→落库回读。
func TestUsageLogWriterFlushAndDrain(t *testing.T) {
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "t.db"), logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close() //nolint:errcheck
	if err := b.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	w := NewUsageLogWriter(b.Writer(), logging.Discard())
	var seen []string
	w.SetSiteUsageHook(func(siteID string, at time.Time) { seen = append(seen, siteID) })

	now := domain.NowDbTime()
	for i := 0; i < 5; i++ {
		if !w.Enqueue(&domain.ProxyUsageLog{
			Id: newGUIDP(), RequestId: "req-1", AccessKeyId: "ak", ProtocolType: "OpenAI",
			RequestModel: "test", AttemptedModel: "test-remote", TargetSiteId: "site-1",
			Status: "success", Source: SanitizeSource("Claude-Code"), AttemptIndex: i,
			IsFinalResult: i == 4, InputTokens: 10, OutputTokens: 3, TotalTokens: 13,
			RequestedAt: now,
		}) {
			t.Fatal("入队失败")
		}
	}
	// 800ms 刷盘窗口内等待落库
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		_ = b.Reader().QueryRow(`SELECT COUNT(*) FROM ProxyUsageLogs`).Scan(&n)
		if n == 5 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	var n int
	if err := b.Reader().QueryRow(`SELECT COUNT(*) FROM ProxyUsageLogs`).Scan(&n); err != nil || n != 5 {
		t.Fatalf("应落库 5 行, got %d err=%v", n, err)
	}
	if len(seen) != 5 || seen[0] != "site-1" {
		t.Fatalf("站点使用钩子异常: %v", seen)
	}
	// 入队未落库行 → Close 排空
	if !w.Enqueue(&domain.ProxyUsageLog{
		Id: newGUIDP(), RequestId: "req-2", AccessKeyId: "ak", ProtocolType: "OpenAI",
		RequestModel: "test", AttemptedModel: "t", TargetSiteId: "s",
		Status: "fail", Source: "proxy", RequestedAt: domain.NowDbTime(),
	}) {
		t.Fatal("入队失败")
	}
	w.Close()
	// Close 后入队拒绝
	if w.Enqueue(&domain.ProxyUsageLog{Id: "x", RequestId: "r", AccessKeyId: "a",
		ProtocolType: "OpenAI", RequestModel: "m", AttemptedModel: "m", TargetSiteId: "s",
		Status: "success", Source: "proxy", RequestedAt: domain.NowDbTime()}) {
		t.Fatal("停机后入队应拒绝")
	}
	if err := b.Reader().QueryRow(`SELECT COUNT(*) FROM ProxyUsageLogs`).Scan(&n); err != nil || n != 6 {
		t.Fatalf("停机排空后应 6 行, got %d err=%v", n, err)
	}
	if w.Dropped() != 1 {
		t.Fatalf("停机丢弃计数应 1, got %d", w.Dropped())
	}
	// 来源归一
	if SanitizeSource("Claude-Code") != "claude-code" || SanitizeSource("zzz") != "proxy" {
		t.Fatal("来源归一异常")
	}
}

func newGUIDP() string { return guid16() }

func guid16() string {
	const hexd = "0123456789abcdef"
	var b [16]byte
	if _, err := crand.Read(b[:]); err != nil {
		panic(err)
	}
	out := make([]byte, 0, 36)
	seg := func(bs ...byte) {
		for _, x := range bs {
			out = append(out, hexd[x>>4], hexd[x&0x0f])
		}
	}
	seg(b[0], b[1], b[2], b[3])
	out = append(out, '-')
	seg(b[4], b[5])
	out = append(out, '-')
	seg(b[6], b[7])
	out = append(out, '-')
	seg(b[8], b[9])
	out = append(out, '-')
	seg(b[10], b[11], b[12], b[13], b[14], b[15])
	return string(out)
}
