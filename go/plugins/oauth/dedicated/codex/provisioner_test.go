package codex

// Codex 供给器测试：1:1 搬运 .NET CodexMultiWorkspaceProvisionTests（身份键 = (chatgpt_account_id, email) 复合）
// + 级联删除 / 网络策略落库 / 等锁期间凭证轮换不被旧导入撤销 等自有用例。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type provCache struct{ routeTargets, modelMetadata, codexAccounts atomic.Int32 }

func (c *provCache) InvalidateRouteTargets()  { c.routeTargets.Add(1) }
func (c *provCache) InvalidateModelMetadata() { c.modelMetadata.Add(1) }
func (c *provCache) InvalidateCodexAccounts() { c.codexAccounts.Add(1) }

type provFixture struct {
	t      *testing.T
	p      *Provisioner
	writer *sql.DB
	reader *sql.DB
	cache  *provCache
}

// newProvFixture 独立临时库 + 单调前进的时钟（CreatedAt 先后稳定）。
func newProvFixture(t *testing.T) *provFixture {
	t.Helper()
	backend, err := sqlite.Open(filepath.Join(t.TempDir(), "prov.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	cache := &provCache{}
	p := NewProvisioner(backend.Writer(), backend.Reader(), cache, nil, logging.Discard())
	tick := int64(0)
	base := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	p.Now = func() time.Time { return base.Add(time.Duration(atomic.AddInt64(&tick, 1)) * time.Millisecond) }
	return &provFixture{t: t, p: p, writer: backend.Writer(), reader: backend.Reader(), cache: cache}
}

func (f *provFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.writer.ExecContext(context.Background(), query, args...); err != nil {
		f.t.Fatalf("exec %q: %v", query[:min(len(query), 70)], err)
	}
}

func (f *provFixture) count(table, where string, args ...any) int {
	f.t.Helper()
	var n int
	q := "SELECT COUNT(*) FROM " + table
	if where != "" {
		q += " WHERE " + where
	}
	if err := f.reader.QueryRow(q, args...).Scan(&n); err != nil {
		f.t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func (f *provFixture) accounts() []*domain.CodexAccount {
	f.t.Helper()
	all, err := listProvisionAccounts(context.Background(), f.reader)
	if err != nil {
		f.t.Fatal(err)
	}
	return all
}

func (f *provFixture) account(id string) *domain.CodexAccount {
	f.t.Helper()
	a, err := loadAccountById(context.Background(), f.reader, id)
	if err != nil || a == nil {
		f.t.Fatalf("account %s: %v %v", id, a, err)
	}
	return a
}

func (f *provFixture) site(id string) *domain.Site {
	f.t.Helper()
	s, err := loadSiteById(context.Background(), f.reader, id)
	if err != nil || s == nil {
		f.t.Fatalf("site %s: %v %v", id, s, err)
	}
	return s
}

func (f *provFixture) managedSites() int {
	return f.count("Sites", "ManagedSource = 'Codex'")
}

func ctx() context.Context { return context.Background() }

func sp(v string) *string { return &v }

// provInput 对齐 .NET 测试 Input(...)：RefreshToken = "rt-" + token，IdToken = "idt"。
func provInput(accountID, email, plan *string, token string, displayName ...*string) ProvisionInput {
	expires := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	in := ProvisionInput{AccountId: accountID, Email: email, PlanType: plan, AccessToken: token,
		RefreshToken: "rt-" + token, IdToken: "idt", TokenExpiresAt: &expires}
	if len(displayName) > 0 {
		in.DisplayName = displayName[0]
	}
	return in
}

func mustProvision(f *provFixture, in ProvisionInput, opts ...*netpolicy.NetworkOperationContext) *domain.CodexAccount {
	f.t.Helper()
	var op *netpolicy.NetworkOperationContext
	if len(opts) > 0 {
		op = opts[0]
	}
	a, err := f.p.ProvisionFromTokens(ctx(), in, op, false)
	if err != nil {
		f.t.Fatalf("ProvisionFromTokens: %v", err)
	}
	return a
}

// seedLegacySite 插入历史形态的托管站点（.NET 测试直接 Insertable(Site)）。
func (f *provFixture) seedLegacySite(name, apiKey, protocol string) string {
	f.t.Helper()
	id := newGUIDD()
	f.exec(`INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, ClientEmulation, IsEnabled, SupportsOpenAi,
		SupportsAnthropic, SupportsResponses, CreatedAt, ManagedSource) VALUES (?, ?, ?, 'standard-root', ?, ?, 'None', 1, 0, 0, 1, ?, 'Codex')`,
		id, name, codexProvisionURL, apiKey, protocol, domain.FormatDbTime(time.Now()))
	return id
}

// seedLegacyAccount 插入历史形态的账号（可空列按指针传，nil → NULL）。
func (f *provFixture) seedLegacyAccount(siteID, displayName string, email, plan, accountID *string, access, refresh string, custom bool) string {
	f.t.Helper()
	id := newGUIDD()
	f.exec(`INSERT INTO CodexAccounts (Id, DisplayName, IsDisplayNameCustom, Email, AccountId, PlanType, AccessToken, RefreshToken, IdToken,
		TokenExpiresAt, LastRefreshAt, LinkedSiteId, IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, CreatedAt)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, NULL, ?, 1, 0, 0, 0, 0, ?)`,
		id, displayName, custom, email, accountID, plan, access, refresh, siteID, domain.FormatDbTime(time.Now()))
	return id
}

// seedLegacyRow 对齐 .NET SeedLegacyRowAsync：无 accountId 的旧账号。
func (f *provFixture) seedLegacyRow(email, token string) {
	f.t.Helper()
	siteID := f.seedLegacySite(email, token, "Responses")
	f.seedLegacyAccount(siteID, "", sp(email), nil, nil, token, "rt-"+token, false)
}

func derefPtr(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func perr(t *testing.T, err error, want error, msg string) {
	t.Helper()
	switch w := want.(type) {
	case nil:
		if err != nil {
			t.Fatalf("%s: 不应报错: %v", msg, err)
		}
	case *WorkspaceRequiredError:
		var got *WorkspaceRequiredError
		if !errors.As(err, &got) {
			t.Fatalf("%s: 应为 WorkspaceRequiredError: %v", msg, err)
		}
		if got.AmbiguousLegacy != w.AmbiguousLegacy {
			t.Fatalf("%s: AmbiguousLegacy got %v want %v", msg, got.AmbiguousLegacy, w.AmbiguousLegacy)
		}
	default:
		if err == nil || err.Error() != want.Error() {
			t.Fatalf("%s: got %v want %q", msg, err, want.Error())
		}
	}
}

// ---- 1:1 搬运 ----

func TestProvisionDoesNotAutoImportModels(t *testing.T) {
	f := newProvFixture(t)
	first := mustProvision(f, provInput(sp("manual-models"), sp("manual@example.com"), sp("plus"), "at-1"))
	if f.count("ModelLibraryItems", "") != 0 || f.count("SiteModelMappings", "") != 0 {
		t.Fatal("供给不应自动导入模型")
	}
	if err := f.p.UpsertRemoteModels(ctx(), first.LinkedSiteId, []RemoteModel{{"chosen-model", "chosen-model"}}); err != nil {
		t.Fatal(err)
	}
	mustProvision(f, provInput(sp("manual-models"), sp("manual@example.com"), sp("pro"), "at-2"))
	if names := f.scalarStrings(`SELECT ModelName FROM ModelLibraryItems`); len(names) != 1 || names[0] != "chosen-model" {
		t.Fatalf("模型库: %v", names)
	}
	if n := f.count("SiteModelMappings", "RemoteModelName = 'chosen-model'"); n != 1 {
		t.Fatalf("重登不得修改既有映射: %d", n)
	}
	// 再次追加：已存在的跳过、不重复。
	if err := f.p.UpsertRemoteModels(ctx(), first.LinkedSiteId, []RemoteModel{{"chosen-model", "x"}, {"chosen-model", "dup"}, {"  ", "blank slug kept?"}}); err != nil {
		t.Fatal(err)
	}
	if n := f.count("SiteModelMappings", "RemoteModelName = 'chosen-model'"); n != 1 {
		t.Fatalf("已存在映射应跳过: %d", n)
	}
}

func (f *provFixture) scalarStrings(query string, args ...any) []string {
	f.t.Helper()
	rows, err := f.reader.QueryContext(ctx(), query, args...)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func TestProvisionSameEmailDifferentWorkspacesCoexist(t *testing.T) {
	f := newProvFixture(t)
	plus := mustProvision(f, provInput(sp("acc-plus"), sp("dev@example.com"), sp("plus"), "at-plus"))
	team := mustProvision(f, provInput(sp("acc-team"), sp("dev@example.com"), sp("team"), "at-team"))
	// 两条独立账号 + 两个独立隐藏 Site，互不覆盖。
	if plus.Id == team.Id || team.LinkedSiteId == plus.LinkedSiteId {
		t.Fatal("同邮箱两个 workspace 是两条账号，不得按邮箱折叠")
	}
	all := f.accounts()
	if len(all) != 2 {
		t.Fatalf("账号数 %d", len(all))
	}
	plusRow, teamRow := f.account(plus.Id), f.account(team.Id)
	if derefPtr(plusRow.Email) != "dev@example.com" || derefPtr(plusRow.PlanType) != "plus" || derefPtr(plusRow.AccessToken) != "at-plus" ||
		plusRow.DisplayName != "dev@example.com (plus)" || plusRow.IsDisplayNameCustom {
		t.Fatalf("plus: %+v", plusRow)
	}
	if derefPtr(teamRow.PlanType) != "team" || derefPtr(teamRow.AccessToken) != "at-team" || teamRow.DisplayName != "dev@example.com (team)" {
		t.Fatalf("team: %+v", teamRow)
	}
	// 隐藏 Site 各自带正确的 Chatgpt-Account-Id；响应协议；托管来源。
	plusSite, teamSite := f.site(plus.LinkedSiteId), f.site(team.LinkedSiteId)
	if derefPtr(plusSite.ExtraHeadersJson) != `{"Chatgpt-Account-Id":"acc-plus"}` || derefPtr(teamSite.ExtraHeadersJson) != `{"Chatgpt-Account-Id":"acc-team"}` {
		t.Fatalf("ExtraHeaders: %q %q", derefPtr(plusSite.ExtraHeadersJson), derefPtr(teamSite.ExtraHeadersJson))
	}
	for _, s := range []*domain.Site{plusSite, teamSite} {
		if !s.SupportsResponses || s.SupportsOpenAi || s.SupportsAnthropic || s.EndpointPathMode != "versioned-base" ||
			s.BaseUrl != codexProvisionURL || derefPtr(s.ManagedSource) != "Codex" || !s.IsEnabled || s.ApiKey == "" || s.Name == "" {
			t.Fatalf("隐藏 Site 形态: %+v", s)
		}
	}
	if plusSite.ApiKey != "at-plus" || teamSite.ApiKey != "at-team" || plusSite.Name != "dev@example.com (plus)" {
		t.Fatalf("Site 名称/Key: %+v", plusSite)
	}
	// 每次 Provision 失效三个缓存域。
	if f.cache.routeTargets.Load() != 2 || f.cache.modelMetadata.Load() != 2 || f.cache.codexAccounts.Load() != 2 {
		t.Fatalf("缓存失效: %+v", f.cache)
	}
}

func TestProvisionSameWorkspaceReloginUpdatesInPlace(t *testing.T) {
	f := newProvFixture(t)
	first := mustProvision(f, provInput(sp("acc-a"), sp("dev@example.com"), sp("plus"), "at-1"))
	second := mustProvision(f, provInput(sp("acc-a"), sp("dev@example.com"), sp("pro"), "at-2"))
	if second.Id != first.Id || second.LinkedSiteId != first.LinkedSiteId {
		t.Fatal("同 workspace 重登按 account_id 幂等更新")
	}
	if len(f.accounts()) != 1 {
		t.Fatalf("账号数 %d", len(f.accounts()))
	}
	row := f.account(first.Id)
	if derefPtr(row.AccessToken) != "at-2" || derefPtr(row.RefreshToken) != "rt-at-2" || derefPtr(row.PlanType) != "pro" || row.LastRefreshAt == nil {
		t.Fatalf("重登后: %+v", row)
	}
	if f.site(first.LinkedSiteId).ApiKey != "at-2" || f.managedSites() != 1 {
		t.Fatal("站点 Key 同步、仍只有一个隐藏 Site")
	}
}

func TestProvisionReauthorizePreservesHistory(t *testing.T) {
	f := newProvFixture(t)
	original := mustProvision(f, provInput(sp("workspace"), sp("member@example.com"), sp("team"), "old", sp("TeamDemo")))
	if err := f.p.UpsertRemoteModels(ctx(), original.LinkedSiteId, []RemoteModel{{"model-a", "model-a"}}); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO CodexQuotaPeriods (Id, AccountId, SiteId, WindowId, Label, DurationSeconds, StartAt, ResetAt, BoundaryUncertain,
		FirstObservedAt, LastObservedAt, InputTokens, CachedTokens, OutputTokens, RequestCount, UnknownCount, AggregatedAt)
		VALUES ('period-1', ?, ?, 'weekly', 'w', 604800, ?, ?, 0, ?, ?, 0, 0, 0, 123, 0, ?)`,
		original.Id, original.LinkedSiteId, domain.FormatDbTime(time.Now()), domain.FormatDbTime(time.Now().Add(time.Hour)),
		domain.FormatDbTime(time.Now()), domain.FormatDbTime(time.Now()), domain.FormatDbTime(time.Now()))
	f.exec(`INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, SiteId, SiteModelName, Priority, ModelPriority,
		InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson) VALUES ('rule-1', 'entry', 'model-a', 'Site', ?, 'model-a', 0, 0, 0, 1, 'AllDay', '[]')`,
		original.LinkedSiteId)
	f.exec(`UPDATE CodexAccounts SET RequiresReauth = 1, IsEnabled = 0 WHERE Id = ?`, original.Id)
	reauthIn := provInput(sp("workspace"), sp("MEMBER@example.com"), sp("team"), "new")
	updated, err := f.p.Reauthorize(ctx(), original.Id, &reauthIn)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Id != original.Id || updated.LinkedSiteId != original.LinkedSiteId || updated.DisplayName != "TeamDemo" || updated.RequiresReauth {
		t.Fatalf("reauthorize: %+v", updated)
	}
	if f.count("CodexQuotaPeriods", "AccountId = ? AND RequestCount = 123", original.Id) != 1 {
		t.Fatal("额度周期历史应保留")
	}
	if f.count("SiteModelMappings", "SiteId = ? AND RemoteModelName = 'model-a'", original.LinkedSiteId) != 1 {
		t.Fatal("模型映射应保留")
	}
	if f.count("ProxyRouteRules", "Id = 'rule-1' AND SiteId = ?", original.LinkedSiteId) != 1 {
		t.Fatal("路由规则应保留")
	}
	if f.site(original.LinkedSiteId).ApiKey != "new" || f.managedSites() != 1 {
		t.Fatal("站点 Key 更新且不新建站点")
	}
	// 重新授权后 RequiresReauth 清除；总开关关闭 → DisabledByFeatureToggle 置位。
	row := f.account(original.Id)
	if row.DisabledByFeatureToggle != true || row.IsEnabled {
		t.Fatalf("总开关关闭时的恢复语义: %+v", row)
	}
}

func TestProvisionReauthorizeRejectsWrongIdentity(t *testing.T) {
	for _, c := range []struct {
		name            string
		workspace, mail *string
	}{
		{"其它 workspace", sp("other-workspace"), sp("member@example.com")},
		{"其它成员", sp("workspace"), sp("other@example.com")},
		{"缺 workspace", nil, sp("member@example.com")},
		{"缺邮箱", sp("workspace"), nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newProvFixture(t)
			original := mustProvision(f, provInput(sp("workspace"), sp("member@example.com"), sp("team"), "old", sp("TeamDemo")))
			newIn := provInput(c.workspace, c.mail, sp("team"), "new")
			_, err := f.p.Reauthorize(ctx(), original.Id, &newIn)
			if err == nil || err.Error() != "登录的账号或工作空间与原账号不一致，或缺少可验证的身份信息；请使用原账号及原工作空间重新授权。" {
				t.Fatalf("应拒绝: %v", err)
			}
			if derefPtr(f.account(original.Id).AccessToken) != "old" || f.site(original.LinkedSiteId).ApiKey != "old" || len(f.accounts()) != 1 {
				t.Fatal("拒绝时不得改动原账号")
			}
		})
	}
	// 凭证不完整 / 账号不存在。
	f := newProvFixture(t)
	emptyIn := provInput(nil, nil, nil, "a")
	if _, err := f.p.Reauthorize(ctx(), "", &emptyIn); err == nil || err.Error() != "授权凭证不完整，请重新登录。" {
		t.Fatalf("空账号 Id: %v", err)
	}
	missingIn := provInput(nil, nil, nil, "a")
	if _, err := f.p.Reauthorize(ctx(), newGUIDD(), &missingIn); err == nil || err.Error() != "原账号已不存在，请刷新列表。" {
		t.Fatalf("账号不存在: %v", err)
	}
	blankIn := provInput(nil, nil, nil, " ")
	if _, err := f.p.Reauthorize(ctx(), newGUIDD(), &blankIn); err == nil || err.Error() != "授权凭证不完整，请重新登录。" {
		t.Fatalf("空白 token: %v", err)
	}
}

func TestProvisionEmailFallbackOnlyMatchesLegacyRows(t *testing.T) {
	f := newProvFixture(t)
	// 存量：无 accountId 的旧账号（早期版本落库形态）。
	legacy := mustProvision(f, provInput(nil, sp("old@example.com"), nil, "at-old"))
	// ① 无 accountId 的新登录 → 邮箱兜底命中该存量，原位更新。
	refreshed := mustProvision(f, provInput(nil, sp("old@example.com"), nil, "at-old-2"))
	if refreshed.Id != legacy.Id {
		t.Fatal("邮箱兜底应命中无身份存量")
	}
	// 相同刷新凭证证明是同一授权，可安全补写 workspace ID。
	claimed := mustProvision(f, provInput(sp("acc-old"), sp("old@example.com"), sp("plus"), "at-old-2"))
	if claimed.Id != legacy.Id {
		t.Fatal("相同刷新凭证应认领存量")
	}
	// ③ 再以另一 workspace 登录同邮箱 → 已无无身份行可认领，新建独立账号。
	withId := mustProvision(f, provInput(sp("acc-new"), sp("old@example.com"), sp("team"), "at-new"))
	if withId.Id == legacy.Id {
		t.Fatal("已带身份的记录绝不被覆盖")
	}
	all := f.accounts()
	if len(all) != 2 {
		t.Fatalf("账号数 %d", len(all))
	}
	legacyRow := f.account(legacy.Id)
	if derefPtr(legacyRow.AccountId) != "acc-old" || derefPtr(legacyRow.AccessToken) != "at-old-2" || legacyRow.DisplayName != "old@example.com (plus)" {
		t.Fatalf("认领后: %+v", legacyRow)
	}
	if derefPtr(f.account(withId.Id).AccessToken) != "at-new" {
		t.Fatal("新 workspace 独立账号")
	}
}

func TestProvisionLegacyClaimRequiresCredentialProof(t *testing.T) {
	f := newProvFixture(t)
	legacy := mustProvision(f, provInput(nil, sp("dev@example.com"), nil, "at-old"))
	// 相同邮箱但不同凭证无法确认 workspace：不能认领，也不能新建可能重复刷新凭证的行。
	_, err := f.p.ProvisionFromTokens(ctx(), provInput(sp("acc-plus"), sp("dev@example.com"), sp("plus"), "at-new"), nil, false)
	perr(t, err, &WorkspaceRequiredError{AmbiguousLegacy: true}, "认领需凭证证明")
	if len(f.accounts()) != 1 {
		t.Fatal("不新建账号")
	}
	row := f.account(legacy.Id)
	if row.AccountId != nil || derefPtr(row.AccessToken) != "at-old" || f.site(legacy.LinkedSiteId).ApiKey != "at-old" {
		t.Fatalf("旧行原样: %+v", row)
	}
	claimed := mustProvision(f, provInput(sp("acc-plus"), sp("dev@example.com"), sp("plus"), "at-old"))
	if claimed.Id != legacy.Id || claimed.LinkedSiteId != legacy.LinkedSiteId {
		t.Fatal("相同刷新凭证可证明归属")
	}
	row = f.account(legacy.Id)
	// 认领治愈彻底：旧默认名（裸邮箱）升级为「邮箱 (plan)」，站点名与账号名同步。
	if derefPtr(row.AccountId) != "acc-plus" || derefPtr(row.AccessToken) != "at-old" || row.DisplayName != "dev@example.com (plus)" ||
		f.site(legacy.LinkedSiteId).Name != "dev@example.com (plus)" || row.IsDisplayNameCustom || len(f.accounts()) != 1 {
		t.Fatalf("认领后: %+v", row)
	}
}

func TestProvisionCustomNameSurvivesRelogin(t *testing.T) {
	f := newProvFixture(t)
	// 默认名建号（plus）→ 重登时订阅升级 pro：默认名跟随升级。
	account := mustProvision(f, provInput(sp("acc-p"), sp("dev@example.com"), sp("plus"), "at-1"))
	mustProvision(f, provInput(sp("acc-p"), sp("dev@example.com"), sp("pro"), "at-2"))
	row := f.account(account.Id)
	if row.DisplayName != "dev@example.com (pro)" || f.site(account.LinkedSiteId).Name != "dev@example.com (pro)" || row.IsDisplayNameCustom {
		t.Fatalf("默认名形态随 plan 升级: %+v", row)
	}
	// 用户自定义名后重登：自定义名绝不覆盖，站点名与账号名同步保持。
	if err := f.p.Update(ctx(), account.Id, sp("我的主力号")); err != nil {
		t.Fatal(err)
	}
	renamed := mustProvision(f, provInput(sp("acc-p"), sp("dev@example.com"), sp("pro"), "at-3"))
	row = f.account(account.Id)
	if renamed.Id != account.Id || row.DisplayName != "我的主力号" || !row.IsDisplayNameCustom || f.site(account.LinkedSiteId).Name != "我的主力号" {
		t.Fatalf("自定义名不被默认名逻辑覆盖: %+v", row)
	}
	// 供给入参带自定义名 → 视为自定义（站点名与账号名同步）。
	named := mustProvision(f, provInput(sp("acc-n"), sp("n@example.com"), sp("pro"), "at-1", sp("  自定义 A ")))
	if named.DisplayName != "  自定义 A " || !named.IsDisplayNameCustom || f.site(named.LinkedSiteId).Name != "  自定义 A " {
		t.Fatalf("入参自定义名原样落库: %+v", named)
	}
}

func TestProvisionUnmarkedLegacyCustomSuffixPreserved(t *testing.T) {
	for _, name := range []string{"Codex 账号 (公司主力)", "dev@example.com (公司主力)"} {
		t.Run(name, func(t *testing.T) {
			f := newProvFixture(t)
			siteID := f.seedLegacySite(name, "at-old", "OpenAI")
			accountID := f.seedLegacyAccount(siteID, name, sp("dev@example.com"), sp("plus"), nil, "at-old", "rt-at-new", false)
			result := mustProvision(f, provInput(sp("acc-l"), sp("dev@example.com"), sp("plus"), "at-new"))
			if result.Id != accountID {
				t.Fatalf("应认领: %s %s", result.Id, accountID)
			}
			saved := f.account(accountID)
			if saved.DisplayName != name || derefPtr(saved.AccountId) != "acc-l" || derefPtr(saved.AccessToken) != "at-new" || f.site(siteID).Name != name {
				t.Fatalf("非默认名后缀保留: %+v", saved)
			}
		})
	}
}

func TestProvisionLegacyFallbackNameUpgradesWhenEmailArrives(t *testing.T) {
	for _, name := range []string{"Codex 账号 (plus)", "OAuth 账号 (plus)"} {
		t.Run(name, func(t *testing.T) {
			f := newProvFixture(t)
			siteID := f.seedLegacySite(name, "at-old", "OpenAI")
			accountID := f.seedLegacyAccount(siteID, name, nil, sp("plus"), nil, "at-old", "rt-at-new", false)
			// 已确认账号的网络操作上下文是无邮箱旧行取得新邮箱时的安全原位更新入口。
			operation := &netpolicy.NetworkOperationContext{
				Account:      &netpolicy.AccountIdentity{ProviderKey: "codex", AccountID: accountID},
				IsolationKey: "test",
				Selection:    netpolicy.AccountNetworkSelection{Mode: netpolicy.ModeDirect},
			}
			result := mustProvision(f, provInput(sp("acc-l"), sp("dev@example.com"), sp("pro"), "at-new"), operation)
			if result.Id != accountID {
				t.Fatalf("应原位更新: %s %s", result.Id, accountID)
			}
			saved := f.account(accountID)
			if saved.DisplayName != "dev@example.com (pro)" || saved.IsDisplayNameCustom || f.site(siteID).Name != "dev@example.com (pro)" {
				t.Fatalf("新邮箱到达后默认名升级: %+v", saved)
			}
		})
	}
}

func TestProvisionLegacyNameWhitelist(t *testing.T) {
	cases := []struct {
		name, site string
		oldPlan    *string
		isCustom   bool
		expected   string
	}{
		{"旧邮箱+旧套餐", "dev@example.com (plus)", sp("plus"), false, "dev@example.com (pro)"},
		{"裸邮箱", "dev@example.com", sp("plus"), false, "dev@example.com (pro)"},
		{"OAuth 兜底名", "OAuth 账号", sp("plus"), false, "dev@example.com (pro)"},
		{"旧套餐缺失不升级", "dev@example.com (plus)", nil, false, "dev@example.com (plus)"},
		{"自定义标记阻止重命名", "dev@example.com (plus)", sp("plus"), true, "dev@example.com (plus)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newProvFixture(t)
			siteID := f.seedLegacySite(c.site, "old", "OpenAI")
			accountID := f.seedLegacyAccount(siteID, c.site, sp("dev@example.com"), c.oldPlan, sp("acc-l"), "old", "old-rt", c.isCustom)
			result := mustProvision(f, provInput(sp("acc-l"), sp("dev@example.com"), sp("pro"), "new"))
			if result.Id != accountID {
				t.Fatalf("应原位更新: %s %s", result.Id, accountID)
			}
			saved := f.account(accountID)
			if saved.DisplayName != c.expected || saved.IsDisplayNameCustom != c.isCustom || f.site(siteID).Name != c.expected {
				t.Fatalf("got %+v want %q custom=%v", saved, c.expected, c.isCustom)
			}
		})
	}
}

func TestProvisionAmbiguousLegacyRowsNotClaimed(t *testing.T) {
	f := newProvFixture(t)
	// 两条同邮箱无身份存量（历史重复）+ 一条别的邮箱无身份存量。
	mustProvision(f, provInput(nil, sp("dev@example.com"), nil, "at-a"))
	f.seedLegacyRow("dev@example.com", "at-b")
	f.seedLegacyRow("other@example.com", "at-c")
	// 无凭证可确认归属时拒绝，保留所有旧行并提示人工处理。
	_, err := f.p.ProvisionFromTokens(ctx(), provInput(sp("acc-x"), sp("dev@example.com"), sp("team"), "at-new"), nil, false)
	perr(t, err, &WorkspaceRequiredError{AmbiguousLegacy: true}, "歧义旧行")
	if n := len(f.accounts()); n != 3 {
		t.Fatalf("无法确认归属时不新建账号: %d", n)
	}
	for _, a := range f.accounts() {
		if a.AccountId != nil {
			t.Fatalf("存量行原样保留: %+v", a)
		}
	}
	if err := f.p.Update(ctx(), "nope", sp("x")); err == nil {
		t.Fatal("改名不存在的账号应报错")
	}
}

func TestProvisionConcurrentSameAccountSingleRow(t *testing.T) {
	// OAuth 回调双击/并发导入：同 accountId 并发供给必须串行化。
	f := newProvFixture(t)
	const n = 6
	var wg sync.WaitGroup
	ids := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			a, err := f.p.ProvisionFromTokens(ctx(), provInput(sp("acc-race"), sp("race@example.com"), sp("plus"), fmt.Sprintf("at-%d", i)), nil, false)
			ids[i], errs[i] = "", err
			if a != nil {
				ids[i] = a.Id
			}
		}(i)
	}
	wg.Wait()
	for i := range errs {
		if errs[i] != nil {
			t.Fatalf("并发供给 %d: %v", i, errs[i])
		}
	}
	first := ids[0]
	for _, id := range ids {
		if id != first {
			t.Fatalf("并发供给应收敛到同一条账号: %v", ids)
		}
	}
	if len(f.accounts()) != 1 || f.managedSites() != 1 {
		t.Fatalf("隐藏 Site 也只有一个: accounts=%d sites=%d", len(f.accounts()), f.managedSites())
	}
}

func TestProvisionCustomNameOfDefaultShapeNeverOverwritten(t *testing.T) {
	// 反审 P2：用户对默认名就地微调（如「email (公司主力)」）与默认名形态无法靠字符串区分——
	// 自定义标记置位后，供给的默认名升级逻辑绝不触碰该名。
	f := newProvFixture(t)
	account := mustProvision(f, provInput(sp("acc-c"), sp("dev@example.com"), sp("team"), "at-1"))
	if err := f.p.Update(ctx(), account.Id, sp("dev@example.com (公司主力)")); err != nil {
		t.Fatal(err)
	}
	relogin := mustProvision(f, provInput(sp("acc-c"), sp("dev@example.com"), sp("team"), "at-2"))
	if relogin.Id != account.Id {
		t.Fatal("原位更新")
	}
	row := f.account(account.Id)
	if row.DisplayName != "dev@example.com (公司主力)" || f.site(account.LinkedSiteId).Name != "dev@example.com (公司主力)" {
		t.Fatalf("同形态自定义名不被默认名升级覆盖: %+v", row)
	}
	// 入参带自定义名时才覆盖。
	if _, err := f.p.ProvisionFromTokens(ctx(), provInput(sp("acc-c"), sp("dev@example.com"), sp("team"), "at-3", sp("新名字")), nil, false); err != nil {
		t.Fatal(err)
	}
	if f.account(account.Id).DisplayName != "新名字" {
		t.Fatal("入参自定义名应覆盖")
	}
}

func TestProvisionSameWorkspaceDifferentMembersCoexist(t *testing.T) {
	// chatgpt_account_id 标识 workspace：同一 team 的多个成员（不同邮箱）共享同一 account_id，
	// 单按 account_id 匹配会令后导入的成员覆盖先导入的成员（线上实际发生的覆盖 bug）。
	f := newProvFixture(t)
	memberA := mustProvision(f, provInput(sp("acc-ws1"), sp("a@example.com"), sp("team"), "at-a"))
	memberB := mustProvision(f, provInput(sp("acc-ws1"), sp("b@example.com"), sp("team"), "at-b"))
	if memberA.Id == memberB.Id {
		t.Fatal("同 workspace 不同成员是两条凭证")
	}
	all := f.accounts()
	if len(all) != 2 {
		t.Fatalf("同 account_id 不同邮箱不得折叠覆盖: %d", len(all))
	}
	rowA, rowB := f.account(memberA.Id), f.account(memberB.Id)
	if derefPtr(rowA.Email) != "a@example.com" || derefPtr(rowA.AccountId) != "acc-ws1" || derefPtr(rowA.AccessToken) != "at-a" || rowA.DisplayName != "a@example.com (team)" {
		t.Fatalf("成员 a: %+v", rowA)
	}
	if derefPtr(rowB.Email) != "b@example.com" || derefPtr(rowB.AccountId) != "acc-ws1" || derefPtr(rowB.AccessToken) != "at-b" || rowB.LinkedSiteId == rowA.LinkedSiteId {
		t.Fatalf("成员 b: %+v", rowB)
	}
}

func TestProvisionMixedIdentitiesKeepAllRows(t *testing.T) {
	// 线上事故完整复现：四份凭证 = 同邮箱 plus+team 双空间 + 同 team 另两个不同邮箱成员。
	f := newProvFixture(t)
	mustProvision(f, provInput(sp("acc-plus"), sp("dev@example.com"), sp("plus"), "at-plus"))
	mustProvision(f, provInput(sp("acc-ws1"), sp("dev@example.com"), sp("team"), "at-dev-team"))
	mustProvision(f, provInput(sp("acc-ws1"), sp("mate1@example.com"), sp("team"), "at-mate1"))
	mustProvision(f, provInput(sp("acc-ws1"), sp("mate2@example.com"), sp("team"), "at-mate2"))
	all := f.accounts()
	if len(all) != 4 {
		t.Fatalf("四份凭证四条账号: %d", len(all))
	}
	byKey := map[string]string{}
	for _, a := range all {
		byKey[derefPtr(a.AccountId)+"|"+derefPtr(a.Email)] = derefPtr(a.AccessToken)
	}
	for key, want := range map[string]string{
		"acc-plus|dev@example.com": "at-plus", "acc-ws1|dev@example.com": "at-dev-team",
		"acc-ws1|mate1@example.com": "at-mate1", "acc-ws1|mate2@example.com": "at-mate2",
	} {
		if byKey[key] != want {
			t.Fatalf("%s: %q want %q", key, byKey[key], want)
		}
	}
	if f.managedSites() != 4 {
		t.Fatalf("隐藏 Site: %d", f.managedSites())
	}
}

// userIdToken 对齐 .NET 测试 Token(userId)：auth.claims 里的 chatgpt_user_id。
func userIdToken(userId string) string {
	return makeJWT(fmt.Sprintf(`{"https://api.openai.com/auth":{"chatgpt_user_id":%q}}`, userId))
}

func withoutEmail(workspace *string, accessToken string, userId *string) ProvisionInput {
	idToken := "invalid-token"
	if userId != nil {
		idToken = userIdToken(*userId)
	}
	return ProvisionInput{AccountId: workspace, AccessToken: accessToken, RefreshToken: "refresh-" + accessToken, IdToken: idToken}
}

func TestProvisionMissingEmailRequiresUniqueUserId(t *testing.T) {
	f := newProvFixture(t)
	a := mustProvision(f, withoutEmail(sp("ws"), "a1", sp("user-a")))
	b := mustProvision(f, withoutEmail(sp("ws"), "b1", sp("user-b")))
	other := mustProvision(f, withoutEmail(sp("other"), "other1", sp("user-a")))
	unknown1 := mustProvision(f, withoutEmail(sp("ws"), "unknown1", nil))
	unknown2 := mustProvision(f, withoutEmail(sp("ws"), "unknown2", nil))
	updated := mustProvision(f, withoutEmail(sp("ws"), "a2", sp("user-a")))
	if a.Id == b.Id || other.Id == a.Id || unknown1.Id == unknown2.Id || updated.Id != a.Id {
		t.Fatalf("身份判定: a=%s b=%s other=%s u1=%s u2=%s upd=%s", a.Id, b.Id, other.Id, unknown1.Id, unknown2.Id, updated.Id)
	}
	all := f.accounts()
	if len(all) != 5 {
		t.Fatalf("账号数 %d", len(all))
	}
	tokens := map[string]string{}
	for _, x := range all {
		tokens[x.Id] = derefPtr(x.AccessToken) + "|" + derefPtr(x.RefreshToken)
	}
	for id, want := range map[string]string{a.Id: "a2|refresh-a2", b.Id: "b1|refresh-b1", other.Id: "other1|refresh-other1",
		unknown1.Id: "unknown1|refresh-unknown1", unknown2.Id: "unknown2|refresh-unknown2"} {
		if tokens[id] != want {
			t.Fatalf("%s: %q want %q", id, tokens[id], want)
		}
	}
	if f.site(b.LinkedSiteId).ApiKey != "b1" {
		t.Fatal("成员 b 的站点 Key 不得被覆盖")
	}
	// 无邮箱且无有效用户 ID 的同 workspace 登录：无法唯一确定 → 每次新建。
	if n := len(f.accounts()); n != 5 {
		t.Fatalf("unknown 行各自独立: %d", n)
	}
}

func TestProvisionEmailCaseVariation(t *testing.T) {
	for _, email := range []string{"Dev@Example.COM", "  dev@example.com  "} {
		t.Run(email, func(t *testing.T) {
			f := newProvFixture(t)
			first := mustProvision(f, provInput(sp("acc-case"), sp("dev@example.com"), sp("plus"), "at-1"))
			second := mustProvision(f, provInput(sp("acc-case"), sp(email), sp("plus"), "at-2"))
			if second.Id != first.Id || second.LinkedSiteId != first.LinkedSiteId || len(f.accounts()) != 1 {
				t.Fatalf("邮箱大小写/空白变化应保持单一凭证: %+v", second)
			}
			all := f.accounts()
			if derefPtr(all[0].AccessToken) != "at-2" || derefPtr(all[0].Email) != email || f.managedSites() != 1 {
				t.Fatalf("归一化仅用于比较，不改变落库邮箱: %+v", all[0])
			}
		})
	}
	for _, accountID := range []*string{nil, sp("acc-legacy")} {
		t.Run("认领旧行 accountId="+derefPtr(accountID), func(t *testing.T) {
			f := newProvFixture(t)
			f.seedLegacyRow("Legacy@Example.com", "at-legacy")
			legacy := f.accounts()[0]
			// 带 workspace 的认领须使用相同 refresh token 证明归属。
			claimed := mustProvision(f, provInput(accountID, sp("legacy@example.com"), sp("plus"), "at-legacy"))
			if claimed.Id != legacy.Id || len(f.accounts()) != 1 || f.managedSites() != 1 {
				t.Fatalf("应认领: %+v", claimed)
			}
		})
	}
}

func TestProvisionMissingWorkspaceRejected(t *testing.T) {
	f := newProvFixture(t)
	first := mustProvision(f, provInput(sp("acc-mix"), sp("mix@example.com"), sp("team"), "at-1"))
	_, err := f.p.ProvisionFromTokens(ctx(), provInput(nil, sp("MIX@example.com"), nil, "at-2"), nil, false)
	perr(t, err, &WorkspaceRequiredError{}, "缺 workspace")
	all := f.accounts()
	if len(all) != 1 || all[0].Id != first.Id || derefPtr(all[0].AccessToken) != "at-1" || f.managedSites() != 1 {
		t.Fatalf("拒绝时不得改动: %+v", all)
	}
}

func TestProvisionEmailChangeCreatesSeparateCredential(t *testing.T) {
	// 上游改邮箱后重登：same account_id + 不同 email 与「同 workspace 另一成员登录」不可区分，
	// 按 CPA 语义新建独立凭证、旧行原样保留，绝不能原位改写旧行的邮箱。
	f := newProvFixture(t)
	first := mustProvision(f, provInput(sp("acc-e"), sp("old@example.com"), sp("plus"), "at-1"))
	second := mustProvision(f, provInput(sp("acc-e"), sp("new@example.com"), sp("plus"), "at-2"))
	if second.Id == first.Id {
		t.Fatal("不同 email 即不同身份键，新建凭证")
	}
	all := f.accounts()
	if len(all) != 2 {
		t.Fatalf("账号数 %d", len(all))
	}
	oldRow, newRow := f.account(first.Id), f.account(second.Id)
	if derefPtr(oldRow.Email) != "old@example.com" || derefPtr(oldRow.AccessToken) != "at-1" || oldRow.DisplayName != "old@example.com (plus)" {
		t.Fatalf("旧行: %+v", oldRow)
	}
	if derefPtr(newRow.Email) != "new@example.com" || derefPtr(newRow.AccessToken) != "at-2" || newRow.DisplayName != "new@example.com (plus)" {
		t.Fatalf("新行: %+v", newRow)
	}
}

func TestProvisionMissingWorkspaceRejectedWithIdentifiedAccounts(t *testing.T) {
	f := newProvFixture(t)
	first := mustProvision(f, provInput(sp("acc-mix"), sp("mix@example.com"), sp("team"), "at-id"))
	mustProvision(f, provInput(sp("acc-other"), sp("mix@example.com"), sp("plus"), "at-other"))
	// 即使历史上已有无 ID 行，也不能继续写入可能属于已识别 workspace 的凭证。
	f.seedLegacyRow("mix@example.com", "at-legacy")
	_, err := f.p.ProvisionFromTokens(ctx(), provInput(nil, sp("mix@example.com"), nil, "at-new"), nil, false)
	perr(t, err, &WorkspaceRequiredError{}, "同邮箱已有已识别账号")
	all := f.accounts()
	if len(all) != 3 || f.managedSites() != 3 {
		t.Fatalf("不得新增: %d", len(all))
	}
	tokens := map[string]string{}
	for _, a := range all {
		tokens[derefPtr(a.AccountId)] = derefPtr(a.AccessToken)
	}
	if tokens["<nil>"] != "at-legacy" || tokens["acc-other"] != "at-other" || derefPtr(f.account(first.Id).AccessToken) != "at-id" {
		t.Fatalf("原行不变: %v", tokens)
	}
}

func TestProvisionConcurrentMixedIdentities(t *testing.T) {
	f := newProvFixture(t)
	var wg sync.WaitGroup
	ids := make([]string, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var id *string
			if i%2 == 0 {
				id = sp("acc-race")
			}
			a, err := f.p.ProvisionFromTokens(ctx(), provInput(id, sp("race-mixed@example.com"), sp("team"), "same-token"), nil, false)
			if err != nil {
				var wr *WorkspaceRequiredError
				if id == nil && errors.As(err, &wr) {
					return
				}
				t.Errorf("供给 %d: %v", i, err)
				return
			}
			ids[i] = a.Id
		}(i)
	}
	wg.Wait()
	distinct := map[string]bool{}
	for _, id := range ids {
		if id != "" {
			distinct[id] = true
		}
	}
	if len(distinct) != 1 {
		t.Fatalf("成功的结果应收敛到一条账号: %v", ids)
	}
	all := f.accounts()
	if len(all) != 1 || derefPtr(all[0].AccountId) != "acc-race" || derefPtr(all[0].RefreshToken) != "rt-same-token" || f.managedSites() != 1 {
		t.Fatalf("不得产生重复凭证: %+v", all)
	}
}

func TestProvisionBatchApplySkipsUnverifiedSamePlan(t *testing.T) {
	// 同套餐不同 workspace 的权限不一定相同，不能同步其他账号。
	f := newProvFixture(t)
	teamA := mustProvision(f, provInput(sp("acc-b1"), sp("a@example.com"), sp("team"), "at-1"))
	teamB := mustProvision(f, provInput(sp("acc-b2"), sp("b@example.com"), sp("team"), "at-2"))
	plus := mustProvision(f, provInput(sp("acc-b3"), sp("c@example.com"), sp("plus"), "at-3"))
	models := []RemoteModel{{"gpt-5", "gpt-5"}, {"gpt-5-codex", "gpt-5-codex"}}
	results, err := f.p.BatchUpsertRemoteModels(ctx(), teamA.Id, models)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 {
		t.Fatalf("原分组内的未验证账号应报告跳过: %+v", results)
	}
	byID := map[string]BatchApplyResult{}
	for _, r := range results {
		byID[r.AccountID] = r
	}
	if !byID[teamA.Id].Ok || intDeref(byID[teamA.Id].ImportedCount) != 2 || byID[teamA.Id].Error != nil {
		t.Fatalf("源账号: %+v", byID[teamA.Id])
	}
	skipped := byID[teamB.Id]
	if skipped.Ok || !strings.Contains(derefPtr(skipped.Error), "权限") || !strings.Contains(derefPtr(skipped.Error), "跳过") || skipped.ImportedCount != nil {
		t.Fatalf("同套餐账号: %+v", skipped)
	}
	for siteID, want := range map[string]int{teamA.LinkedSiteId: 2, teamB.LinkedSiteId: 0, plus.LinkedSiteId: 0} {
		if n := f.count("SiteModelMappings", "SiteId = ? AND RemoteModelName IN ('gpt-5','gpt-5-codex')", siteID); n != want {
			t.Fatalf("站点 %s 映射 %d want %d", siteID, n, want)
		}
	}
	if f.count("ModelLibraryItems", "") != 2 {
		t.Fatal("模型库两条")
	}
	if _, err := f.p.BatchUpsertRemoteModels(ctx(), "nope", models); err == nil {
		t.Fatal("源账号不存在应报错")
	}
}

// ---- 自有用例 ----

// fakePolicyStore 记录事务内调用（验证与凭证同事务）。
type fakePolicyStore struct {
	mu      sync.Mutex
	set     []netpolicy.AccountIdentity
	deleted []netpolicy.AccountIdentity
	fail    error
}

func (f *fakePolicyStore) SetInTx(ctx context.Context, tx *sql.Tx, account netpolicy.AccountIdentity, selection netpolicy.AccountNetworkSelection,
	expectedRevision *string, expectedProfileRevision *int64,
) (netpolicy.AccountNetworkPolicyState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.set = append(f.set, account)
	// 必须能看见同事务内刚插入的账号（策略与凭证同时可见）。
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM CodexAccounts WHERE Id=?`, account.AccountID).Scan(&n); err != nil {
		return netpolicy.AccountNetworkPolicyState{}, err
	}
	if n != 1 {
		return netpolicy.AccountNetworkPolicyState{}, errors.New("account not visible in transaction")
	}
	if f.fail != nil {
		return netpolicy.AccountNetworkPolicyState{}, f.fail
	}
	return netpolicy.AccountNetworkPolicyState{Account: account, Selection: selection}, nil
}

func (f *fakePolicyStore) DeleteInTx(ctx context.Context, tx *sql.Tx, account netpolicy.AccountIdentity, expectedRevision *string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, account)
	return f.fail
}

func TestProvisionNetworkPolicyInSameTransaction(t *testing.T) {
	f := newProvFixture(t)
	store := &fakePolicyStore{}
	f.p.Policies = store
	// 登录流程：账号尚未落库，操作上下文不带账号身份（经身份解析新建）。
	operation := &netpolicy.NetworkOperationContext{
		IsolationKey: "login-1",
		Selection:    netpolicy.AccountNetworkSelection{Mode: netpolicy.ModeDirect},
	}
	// 新建账号 + 落策略：策略写入发生在同一事务，失败则整体回滚。
	store.fail = errors.New("synthetic policy failure")
	if _, err := f.p.ProvisionFromTokens(ctx(), provInput(sp("acc-np"), sp("np@example.com"), sp("plus"), "at-1"), operation, true); err == nil {
		t.Fatal("策略失败应回滚")
	}
	if len(f.accounts()) != 0 || f.managedSites() != 0 {
		t.Fatal("策略失败不得留下账号/站点")
	}
	if len(store.set) != 1 {
		t.Fatalf("失败尝试应已尝试写入策略（同事务回滚）: %+v", store.set)
	}
	store.set, store.fail = nil, nil
	created, err := f.p.ProvisionFromTokens(ctx(), provInput(sp("acc-np"), sp("np@example.com"), sp("plus"), "at-1"), operation, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.set) != 1 || store.set[0].AccountID != created.Id || store.set[0].ProviderKey != "codex" {
		t.Fatalf("策略应以新建账号身份写入: %+v", store.set)
	}
	// 策略存储不可用时要求落策略 → network_policy_unavailable，且不留半成品。
	f2 := newProvFixture(t)
	_, err = f2.p.ProvisionFromTokens(ctx(), provInput(sp("acc-np"), sp("np@example.com"), sp("plus"), "at-1"),
		&netpolicy.NetworkOperationContext{IsolationKey: "x", Selection: netpolicy.AccountNetworkSelection{Mode: netpolicy.ModeDirect}}, true)
	var pe *netpolicy.PolicyError
	if !errors.As(err, &pe) || pe.Code != "network_policy_unavailable" || len(f2.accounts()) != 0 {
		t.Fatalf("network_policy_unavailable: %v", err)
	}
}

// 等锁期间已完成的凭证轮换不得被携带旧 refresh token 的导入撤销。
func TestProvisionPreservesRotatedCredentialsOnStaleImport(t *testing.T) {
	f := newProvFixture(t)
	account := mustProvision(f, provInput(sp("acc-r"), sp("r@example.com"), sp("plus"), "a1"))
	// 占住凭证锁：供给器解析到 candidate (a1/rt-a1) 后在锁上等待。
	release, err := LockCredentials(ctx(), account.Id)
	if err != nil {
		t.Fatal(err)
	}
	resolved := make(chan struct{})
	var resolvedOnce sync.Once
	f.p.onCandidateResolved = func() { resolvedOnce.Do(func() { close(resolved) }) }
	done := make(chan *domain.CodexAccount, 1)
	errCh := make(chan error, 1)
	go func() {
		a, err := f.p.ProvisionFromTokens(ctx(), provInput(sp("acc-r"), sp("r@example.com"), sp("pro"), "a1"), nil, false)
		if err != nil {
			errCh <- err
			return
		}
		done <- a
	}()
	// candidate 已解析（a1/rt-a1）：此刻模拟后台刷新完成轮换 (a2, r2)，再放锁。
	select {
	case <-resolved:
	case <-time.After(5 * time.Second):
		t.Fatal("供给器未解析身份")
	}
	f.exec(`UPDATE CodexAccounts SET AccessToken='a2', RefreshToken='r2' WHERE Id=?`, account.Id)
	f.exec(`UPDATE Sites SET ApiKey='a2' WHERE Id=?`, account.LinkedSiteId)
	release()
	select {
	case err := <-errCh:
		t.Fatal(err)
	case a := <-done:
		if a.Id != account.Id {
			t.Fatal("原位更新")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("供给未返回")
	}
	row := f.account(account.Id)
	// 轮换结果保留；订阅等非凭证字段仍更新。
	if derefPtr(row.AccessToken) != "a2" || derefPtr(row.RefreshToken) != "r2" || derefPtr(row.PlanType) != "pro" {
		t.Fatalf("旧导入不得撤销轮换: access=%q refresh=%q plan=%q", derefPtr(row.AccessToken), derefPtr(row.RefreshToken), derefPtr(row.PlanType))
	}
	if f.site(account.LinkedSiteId).ApiKey != "a2" {
		t.Fatal("站点 Key 跟随保留的凭证")
	}
	// 独立登录（refresh token 与 candidate 不同）仍是权威。
	mustProvision(f, provInput(sp("acc-r"), sp("r@example.com"), sp("pro"), "a3"))
	if row := f.account(account.Id); derefPtr(row.AccessToken) != "a3" || derefPtr(row.RefreshToken) != "rt-a3" {
		t.Fatalf("独立登录应覆盖: %+v", row)
	}
}

func TestProvisionDeprovisionCascades(t *testing.T) {
	f := newProvFixture(t)
	store := &fakePolicyStore{}
	f.p.Policies = store
	keep := mustProvision(f, provInput(sp("keep"), sp("keep@example.com"), sp("plus"), "at-keep"))
	doomed := mustProvision(f, provInput(sp("doomed"), sp("doomed@example.com"), sp("plus"), "at-doomed"))
	if err := f.p.UpsertRemoteModels(ctx(), doomed.LinkedSiteId, []RemoteModel{{"m-doomed", "m-doomed"}, {"m-both", "m-both"}}); err != nil {
		t.Fatal(err)
	}
	if err := f.p.UpsertRemoteModels(ctx(), keep.LinkedSiteId, []RemoteModel{{"m-both", "m-both"}}); err != nil {
		t.Fatal(err)
	}
	// 指向被删站点的直接规则 + 仍被保留站点支撑的共享入口。
	f.exec(`INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, SiteId, SiteModelName, Priority, ModelPriority,
		InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson) VALUES ('r-1', 'm-doomed', 'm-doomed', 'Site', ?, 'm-doomed', 0, 0, 0, 1, 'AllDay', '[]')`, doomed.LinkedSiteId)
	f.exec(`INSERT INTO CodexQuotaPeriods (Id, AccountId, SiteId, WindowId, Label, DurationSeconds, StartAt, ResetAt, BoundaryUncertain,
		FirstObservedAt, LastObservedAt, InputTokens, CachedTokens, OutputTokens, RequestCount, UnknownCount, AggregatedAt)
		VALUES ('p-doomed', ?, ?, 'weekly', 'w', 604800, '2026-12-01 08:00:00', '2026-12-08 08:00:00', 0, '2026-12-01 08:00:00', '2026-12-01 08:00:00', 0, 0, 0, 1, 0, '2026-12-01 08:00:00')`,
		doomed.Id, doomed.LinkedSiteId)
	f.exec(`INSERT INTO CodexQuotaPeriods (Id, AccountId, SiteId, WindowId, Label, DurationSeconds, StartAt, ResetAt, BoundaryUncertain,
		FirstObservedAt, LastObservedAt, InputTokens, CachedTokens, OutputTokens, RequestCount, UnknownCount, AggregatedAt)
		VALUES ('p-keep', ?, ?, 'weekly', 'w', 604800, '2026-12-01 08:00:00', '2026-12-08 08:00:00', 0, '2026-12-01 08:00:00', '2026-12-01 08:00:00', 0, 0, 0, 1, 0, '2026-12-01 08:00:00')`,
		keep.Id, keep.LinkedSiteId)

	if err := f.p.Deprovision(ctx(), doomed.Id); err != nil {
		t.Fatal(err)
	}
	// 级联：账号、隐藏站点、其映射、直接规则、额度周期；策略在删除账号前同事务删除。
	if f.count("CodexAccounts", "Id = ?", doomed.Id) != 0 || f.count("Sites", "Id = ?", doomed.LinkedSiteId) != 0 ||
		f.count("SiteModelMappings", "SiteId = ?", doomed.LinkedSiteId) != 0 || f.count("ProxyRouteRules", "Id = 'r-1'") != 0 ||
		f.count("CodexQuotaPeriods", "AccountId = ?", doomed.Id) != 0 {
		t.Fatal("级联删除不完整")
	}
	if len(store.deleted) != 1 || store.deleted[0].AccountID != doomed.Id || store.deleted[0].ProviderKey != "codex" {
		t.Fatalf("应同事务删除策略: %+v", store.deleted)
	}
	// 保留账号及其映射/周期；共享模型库条目不删。
	if f.count("CodexAccounts", "Id = ?", keep.Id) != 1 || f.count("Sites", "Id = ?", keep.LinkedSiteId) != 1 ||
		f.count("SiteModelMappings", "SiteId = ?", keep.LinkedSiteId) != 1 || f.count("CodexQuotaPeriods", "Id = 'p-keep'") != 1 ||
		f.count("ModelLibraryItems", "") != 2 {
		t.Fatal("不得波及其它账号")
	}
	// 不存在的账号 → 报错。
	if err := f.p.Deprovision(ctx(), "nope"); err == nil {
		t.Fatal("不存在的账号应报错")
	}
	// 策略删除失败 → 整体回滚。
	f2 := newProvFixture(t)
	store2 := &fakePolicyStore{fail: errors.New("policy down")}
	f2.p.Policies = store2
	victim := mustProvision(f2, provInput(sp("v"), sp("v@example.com"), sp("plus"), "at-v"))
	if err := f2.p.Deprovision(ctx(), victim.Id); err == nil {
		t.Fatal("策略失败应导致删除失败")
	}
	if f2.count("CodexAccounts", "Id = ?", victim.Id) != 1 || f2.count("Sites", "Id = ?", victim.LinkedSiteId) != 1 {
		t.Fatal("失败应回滚")
	}
}

func TestProvisionSiteHeadersJSONEncoding(t *testing.T) {
	// 对齐 System.Text.Json 默认编码器：转义 HTML 敏感字符与非 ASCII。
	cases := map[string]string{
		"acc-plus":          `{"Chatgpt-Account-Id":"acc-plus"}`,
		"  padded  ":        `{"Chatgpt-Account-Id":"padded"}`,
		`a"b\c`:             `{"Chatgpt-Account-Id":"a\"b\\c"}`,
		"<+&'>":             `{"Chatgpt-Account-Id":"\u003C\u002B\u0026\u0027\u003E"}`,
		"中\u0301\U0001F600": `{"Chatgpt-Account-Id":"\u4E2D\u0301\uD83D\uDE00"}`,
		" \ta\nb\tc ":       `{"Chatgpt-Account-Id":"a\nb\tc"}`,
	}
	for in, want := range cases {
		site := &domain.Site{}
		updateSiteExtraHeaders(site, sp(in))
		if derefPtr(site.ExtraHeadersJson) != want {
			t.Errorf("%q: got %s want %s", in, derefPtr(site.ExtraHeadersJson), want)
		}
	}
	site := &domain.Site{ExtraHeadersJson: strPtr("stale")}
	updateSiteExtraHeaders(site, sp("  "))
	if site.ExtraHeadersJson != nil {
		t.Fatal("无 accountId → NULL")
	}
}

func intDeref(p *int) int {
	if p == nil {
		return -1
	}
	return *p
}

// 反审补充：C# 空值语义细节。
func TestProvisionCSharpNullSemantics(t *testing.T) {
	f := newProvFixture(t)
	// AccountId / Email / PlanType 用 IsNullOrEmpty：纯空白也算「有值」，原样落库。
	first := mustProvision(f, provInput(sp("  "), sp("  "), sp("  "), "at-1"))
	row := f.account(first.Id)
	// 默认显示名另按 IsNullOrWhiteSpace 判定：纯空白邮箱/套餐 → 兜底名「Codex 账号」。
	if derefPtr(row.AccountId) != "  " || derefPtr(row.Email) != "  " || derefPtr(row.PlanType) != "  " || first.DisplayName != "Codex 账号" {
		t.Fatalf("纯空白原样落库: account=%q email=%q plan=%q name=%q", derefPtr(row.AccountId), derefPtr(row.Email), derefPtr(row.PlanType), first.DisplayName)
	}
	// ExtraHeadersJson：AccountId 去首尾空白后为空 → NULL。
	if f.site(first.LinkedSiteId).ExtraHeadersJson != nil {
		t.Fatalf("空白 AccountId 不应写请求头: %q", derefPtr(f.site(first.LinkedSiteId).ExtraHeadersJson))
	}
	// 空串 Email/PlanType 不覆盖既有值（IsNullOrEmpty）。
	f.exec(`UPDATE CodexAccounts SET Email='keep@example.com', PlanType='pro' WHERE Id=?`, first.Id)
	mustProvision(f, provInput(sp("  "), sp(""), sp(""), "at-2"))
	row = f.account(first.Id)
	if derefPtr(row.Email) != "keep@example.com" || derefPtr(row.PlanType) != "pro" {
		t.Fatalf("空串不覆盖: %+v", row)
	}
	// 纯空白 workspace 无法通过身份校验（NormalizeKey → null），与 .NET 一致。
	blankWs := provInput(sp("  "), sp("keep@example.com"), sp("pro"), "at-3")
	if _, err := f.p.Reauthorize(ctx(), first.Id, &blankWs); err == nil {
		t.Fatal("空白 workspace 的重新授权应被拒绝")
	}
	f.exec(`UPDATE CodexAccounts SET AccountId='ws-1' WHERE Id=?`, first.Id)
	// 重新授权：账号 Id 大小写不敏感（Guid 等值）。
	upper := strings.ToUpper(first.Id)
	reauthIn := provInput(sp("ws-1"), sp("KEEP@example.com"), sp("pro"), "at-3")
	updated, err := f.p.Reauthorize(ctx(), upper, &reauthIn)
	if err != nil || updated.Id != first.Id {
		t.Fatalf("Guid 等值不区分大小写: %+v %v", updated, err)
	}
	if derefPtr(f.account(first.Id).AccessToken) != "at-3" {
		t.Fatal("重新授权应更新令牌")
	}
}
