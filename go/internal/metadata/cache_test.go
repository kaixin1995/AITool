package metadata

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"strings"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/storage"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func newCacheDB(t *testing.T) (*Cache, *sqlite.Backend) {
	t.Helper()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "meta.db"), logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if err := b.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	return NewCache(b.Reader(), logging.Discard()), b
}

func insert(t *testing.T, b *sqlite.Backend, e any) {
	t.Helper()
	if err := storage.Insert(context.Background(), b.Writer(), e); err != nil {
		t.Fatalf("insert %T: %v", e, err)
	}
}

const (
	siteA  = "11111111-1111-1111-1111-111111111111"
	siteB  = "22222222-2222-2222-2222-222222222222"
	keyA1  = "33333333-3333-3333-3333-333333333331"
	keyA2  = "33333333-3333-3333-3333-333333333332"
	entryX = "44444444-4444-4444-4444-444444444444"
)

func seedSites(t *testing.T, b *sqlite.Backend) {
	insert(t, b, &domain.Site{Id: siteA, Name: "站点A", BaseUrl: "https://a.example.com", EndpointPathMode: "standard-root",
		ApiKey: "sk-site-a", ProtocolType: "OpenAI", SupportsOpenAi: true, IsEnabled: true,
		CreatedAt: domain.NowDbTime(), ClientEmulation: domain.EmulationNone})
	insert(t, b, &domain.Site{Id: siteB, Name: "站点B", BaseUrl: "https://b.example.com", EndpointPathMode: "versioned-base",
		ApiKey: "sk-site-b", ProtocolType: "Anthropic", SupportsAnthropic: true, IsEnabled: true,
		CreatedAt: domain.NowDbTime(), ClientEmulation: domain.EmulationNone})
	// 站点A 两把 Key（优先级 0/1）
	insert(t, b, &domain.SiteKey{Id: keyA1, SiteId: siteA, KeyValue: "sk-a1", Priority: 0, IsEnabled: true, CreatedAt: domain.NowDbTime()})
	insert(t, b, &domain.SiteKey{Id: keyA2, SiteId: siteA, KeyValue: "sk-a2", Priority: 1, IsEnabled: true, CreatedAt: domain.NowDbTime()})
	insert(t, b, &domain.ProxyRouteEntry{Id: entryX, EntryName: "entry-x", CreatedAt: domain.NowDbTime()})
}

func TestMultiKeyExpansionAndOrder(t *testing.T) {
	c, b := newCacheDB(t)
	seedSites(t, b)
	// 模型 m1：A 站（两 Key 展开）+ B 站（ApiKey 回退单条）
	insert(t, b, &domain.ProxyRouteRule{Id: "r1", ExternalModelName: "m1", UpstreamModelName: "up1", TargetKind: "Site",
		SiteId: siteA, SiteModelName: "remote-a", Priority: 0, ModelPriority: 0, InstancePriority: 0,
		IsEnabled: true, AvailabilityMode: "AllDay"})
	insert(t, b, &domain.ProxyRouteRule{Id: "r2", ExternalModelName: "m1", UpstreamModelName: "up1b", TargetKind: "Site",
		SiteId: siteB, SiteModelName: "remote-b", Priority: 1, ModelPriority: 0, InstancePriority: 0,
		IsEnabled: true, AvailabilityMode: "AllDay"})

	targets, err := c.GetRouteTargets(context.Background(), "m1")
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 3 {
		t.Fatalf("应 3 条候选（A×2Key + B×1）, got %d", len(targets))
	}
	// A 的两条在前（Priority 0 < 1），Key 按 Priority 排序
	if targets[0].SiteKeyId != keyA1 || targets[1].SiteKeyId != keyA2 || targets[2].SiteKeyId != "" {
		t.Fatalf("Key 展开顺序异常: %v %v %v", targets[0].SiteKeyId, targets[1].SiteKeyId, targets[2].SiteKeyId)
	}
	if targets[0].ApiKey != "sk-a1" || targets[2].ApiKey != "sk-site-b" {
		t.Fatal("ApiKey 回退语义异常")
	}
	// 协议解析
	if targets[0].ProtocolType != ProtocolOpenAI || targets[2].ProtocolType != ProtocolAnthropic {
		t.Fatalf("协议解析异常: %s %s", targets[0].ProtocolType, targets[2].ProtocolType)
	}
	// 熔断键：同站不同 Key 各自独立
	if targets[0].CircuitKey == targets[1].CircuitKey {
		t.Fatal("不同 Key 熔断键应不同")
	}
	// 熔断键与 .NET Guid 布局一致性：抽查 D 格式渲染（36 位含连字符）
	if len(targets[0].CircuitKey.NETGuidString()) != 36 {
		t.Fatal("Guid D 格式渲染异常")
	}
}

// 单层路由引用展开 + 防深层扁平化 + 引用组时间窗双校验。
func TestRouteEntryReferenceExpansion(t *testing.T) {
	c, b := newCacheDB(t)
	seedSites(t, b)
	// 源入口 entry-x：A 站直连
	insert(t, b, &domain.ProxyRouteRule{Id: "rx1", ExternalModelName: "entry-x", UpstreamModelName: "upx", TargetKind: "Site",
		SiteId: siteA, SiteModelName: "remote-x", Priority: 0, IsEnabled: true,
		AvailabilityMode: "AvailableOnly", TimeRangesJson: `[{"start":"00:00","end":"23:59"}]`})
	// 根入口 main：引用 entry-x（根窗口全天）+ 直连 B 站
	insert(t, b, &domain.ProxyRouteRule{Id: "rm1", ExternalModelName: "main", UpstreamModelName: "ref", TargetKind: "RouteEntry",
		TargetRouteEntryId: ptrStrT(entryX), TargetRouteEntryName: ptrStrT("entry-x"),
		SiteId: siteA, SiteModelName: "remote-x", Priority: 0, IsEnabled: true, AvailabilityMode: "AllDay"})
	insert(t, b, &domain.ProxyRouteRule{Id: "rm2", ExternalModelName: "main", UpstreamModelName: "upb", TargetKind: "Site",
		SiteId: siteB, SiteModelName: "remote-b", Priority: 1, IsEnabled: true, AvailabilityMode: "AllDay"})

	targets, err := c.GetRouteTargets(context.Background(), "main")
	if err != nil {
		t.Fatal(err)
	}
	// B 直连 1 条 + 引用展开 2 条（A 的 entry-x 两把 Key 各一条）
	if len(targets) != 3 {
		t.Fatalf("应 3 条, got %d", len(targets))
	}
	var ref *RouteTarget
	for _, tg := range targets {
		if tg.SourceRouteEntryId == entryX {
			ref = tg
		}
	}
	if ref == nil {
		t.Fatal("引用展开候选缺失")
	}
	if ref.ExternalModelName != "main" || ref.FallbackGroupId == "" || ref.SourceRouteEntryName != "entry-x" {
		t.Fatalf("引用元数据异常: %+v", ref)
	}
	// 父窗口（根规则 AllDay）+ 自身窗口（entry-x AvailableOnly 全天）双校验
	if !IsTargetAvailable(time.Date(2026, 11, 30, 12, 0, 0, 0, time.Local), ref) {
		t.Fatal("双窗口应可用")
	}
	// 引用展开后源入口自身仍可独立访问（两把 Key）
	srcTargets, _ := c.GetRouteTargets(context.Background(), "entry-x")
	if len(srcTargets) != 2 || srcTargets[0].ExternalModelName != "entry-x" {
		t.Fatal("源入口独立访问异常")
	}
	// 引用不可达（目标入口禁用）→ 候选缺失
	var e domain.ProxyRouteEntry
	if err := storage.Update(context.Background(), b.Writer(), &domain.ProxyRouteEntry{Id: entryX, EntryName: "entry-x", IsDisabled: true, CreatedAt: domain.NowDbTime()}, `Id = ?`, entryX); err != nil {
		t.Fatal(err)
	}
	c.Invalidate()
	targets2, _ := c.GetRouteTargets(context.Background(), "main")
	if len(targets2) != 1 {
		t.Fatalf("引用禁用后应仅剩直连 1 条, got %d", len(targets2))
	}
	_ = e
}

// 时间窗边界：跨午夜 + Unavailable 语义。
func TestAvailabilityWindows(t *testing.T) {
	// 跨午夜 22:00-06:00
	if !IsAvailableAt(time.Date(2026, 11, 30, 23, 0, 0, 0, time.Local), "AvailableOnly", `[{"start":"22:00","end":"06:00"}]`) {
		t.Fatal("23:00 应在跨午夜窗口内")
	}
	if IsAvailableAt(time.Date(2026, 11, 30, 12, 0, 0, 0, time.Local), "AvailableOnly", `[{"start":"22:00","end":"06:00"}]`) {
		t.Fatal("12:00 不应在窗口内")
	}
	// Unavailable：命中即不可用
	if IsAvailableAt(time.Date(2026, 11, 30, 12, 0, 0, 0, time.Local), "Unavailable", `[{"start":"11:00","end":"13:00"}]`) {
		t.Fatal("Unavailable 命中应不可用")
	}
	// 异常模式归一为全天
	if !IsAvailableAt(time.Date(2026, 11, 30, 3, 0, 0, 0, time.Local), "Weird", ``) {
		t.Fatal("异常模式应全天可用")
	}
}

// AccessKey 校验（大写哈希归一）。
func TestAccessKeyValidation(t *testing.T) {
	c, b := newCacheDB(t)
	ak := &domain.ProxyAccessKey{Id: "55555555-5555-5555-5555-555555555555", KeyName: "k1",
		AccessKeyHash: AccessKeyHash("sk-live-1"), MaskedValue: "sk-***", IsEnabled: true}
	insert(t, b, ak)
	got, err := c.ValidateAccessKey(context.Background(), "sk-live-1")
	if err != nil || got == nil || got.KeyName != "k1" {
		t.Fatalf("校验失败: %v %+v", err, got)
	}
	if got2, _ := c.ValidateAccessKey(context.Background(), "wrong"); got2 != nil {
		t.Fatal("错误 token 应未命中")
	}
	// 小写存储的哈希也能命中（双侧归一）
	insert(t, b, &domain.ProxyAccessKey{Id: "66666666-6666-6666-6666-666666666666", KeyName: "k2",
		AccessKeyHash: stringsLower(AccessKeyHash("sk-live-2")), MaskedValue: "sk-***", IsEnabled: true})
	c.Invalidate() // 缓存构建后的新插入需显式失效（管理写契约）
	if got3, _ := c.ValidateAccessKey(context.Background(), "sk-live-2"); got3 == nil {
		t.Fatal("小写哈希存储应被归一命中")
	}
}

// 失效 + singleflight 并发。
func TestInvalidateAndConcurrentSingleflight(t *testing.T) {
	c, b := newCacheDB(t)
	seedSites(t, b)
	insert(t, b, &domain.ProxyRouteRule{Id: "r1", ExternalModelName: "m1", UpstreamModelName: "up", TargetKind: "Site",
		SiteId: siteA, SiteModelName: "remote-a", Priority: 0, IsEnabled: true, AvailabilityMode: "AllDay"})
	ctx := context.Background()
	if _, err := c.GetRouteTargets(ctx, "m1"); err != nil {
		t.Fatal(err)
	}
	// 并发 50 读 + 10 失效（-race 验证）
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			for j := 0; j < 20; j++ {
				_, _ = c.GetRouteTargets(ctx, "m1")
				_, _ = c.GetRuntimeSettings(ctx)
			}
			done <- struct{}{}
		}()
	}
	for i := 0; i < 10; i++ {
		c.Invalidate()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	if _, err := c.GetRouteTargets(ctx, "m1"); err != nil {
		t.Fatal(err)
	}
}

func TestRouteEntryReferenceCaseInsensitiveGUID(t *testing.T) {
	c, b := newCacheDB(t)
	seedSites(t, b)
	entryID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	upperRef := strings.ToUpper(entryID)
	insert(t, b, &domain.ProxyRouteEntry{Id: entryID, EntryName: "pool-src", IsDisabled: false, CreatedAt: domain.DbTime{Time: time.Now().UTC()}})
	insert(t, b, &domain.ProxyRouteRule{Id: "r-leaf", ExternalModelName: "pool-src", UpstreamModelName: "up", TargetKind: "Site",
		SiteId: siteA, SiteModelName: "remote-a", Priority: 0, IsEnabled: true, AvailabilityMode: "AllDay"})
	insert(t, b, &domain.ProxyRouteRule{Id: "r-ref", ExternalModelName: "public-entry", UpstreamModelName: "", TargetKind: "RouteEntry",
		TargetRouteEntryId: &upperRef, Priority: 0, IsEnabled: true, AvailabilityMode: "AllDay"})

	targets, err := c.GetRouteTargets(context.Background(), "public-entry")
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) == 0 || targets[0].SourceRouteEntryName != "pool-src" {
		t.Fatalf("expected uppercase TargetRouteEntryId to resolve pool-src, got %+v", targets)
	}
}

func ptrStrT(s string) *string { return &s }

func stringsLower(s string) string { return strings.ToLower(s) }
