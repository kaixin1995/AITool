package core

// G2.2 端点级行为测试（plugins/admin/core 的第一个测试文件）：厂商目录 / 价格表 / 模型列表分组。
// 对照 ModelsApiController：裸对象响应、HTTP 200 + success=false 的业务失败、[FromBody] null → 400、
// ApiResponse 键序（success / message / errorCode / data）与非泛型响应无 data 键。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/vendorcatalog"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func newModelsFixture(t *testing.T) (*Plugin, string) {
	t.Helper()
	dir := t.TempDir()
	backend, err := sqlite.Open(filepath.Join(dir, "admin.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := New(Deps{
		Reader: backend.Reader(), Writer: backend.Writer(),
		Pricing: pricing.NewDefault(dir, nil), VendorCatalog: vendorcatalog.NewDefault(dir),
	})
	return p, dir
}

type recorded struct {
	status int
	body   string
}

func call(t *testing.T, h http.HandlerFunc, method, body string) recorded {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, "/api/admin/models/x", nil)
	} else {
		r = httptest.NewRequest(method, "/api/admin/models/x", strings.NewReader(body))
	}
	w := httptest.NewRecorder()
	h(w, r)
	return recorded{w.Code, w.Body.String()}
}

// keys 按出现顺序提取顶层 JSON 键（断言键序与有无 data 键）。
func topKeys(t *testing.T, body string) []string {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(body))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		t.Fatalf("顶层应为对象: %v %s", err, body)
	}
	var keys []string
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k.(string))
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

func TestVendorCatalogEndpoints(t *testing.T) {
	p, dir := newModelsFixture(t)
	// GET：无文件无模板 → 兜底目录并写回；裸对象（无 success/data 包装）。
	res := call(t, p.getVendorCatalog, http.MethodGet, "")
	if res.status != 200 || strings.Contains(res.body, "\"success\"") {
		t.Fatalf("GET vendor-catalog: %d %s", res.status, res.body)
	}
	if got := topKeys(t, res.body); len(got) != 2 || got[0] != "vendors" || got[1] != "rules" {
		t.Fatalf("GET 顶层键: %v", got)
	}
	if !strings.Contains(res.body, `"vendorName":"未分类"`) || !strings.Contains(res.body, `"sortOrder":999`) {
		t.Fatalf("GET 兜底目录: %s", res.body)
	}
	if _, err := filepath.Abs(dir); err != nil {
		t.Fatal(err)
	}
	// PUT：合法目录 → 非泛型 Ok（无 data 键、message 有值、errorCode null）。
	res = call(t, p.saveVendorCatalog, http.MethodPut, `{"vendors":[{"vendorName":"OpenAI","sortOrder":1,"headerBackground":"#oai"}],"rules":[{"vendorName":"openai","pattern":" gpt* ","matchType":"WILDCARD","priority":2}]}`)
	if res.status != 200 {
		t.Fatalf("PUT: %d %s", res.status, res.body)
	}
	if got := topKeys(t, res.body); strings.Join(got, ",") != "success,message,errorCode" {
		t.Fatalf("PUT 顶层键: %v", got)
	}
	if !strings.Contains(res.body, `"success":true`) || !strings.Contains(res.body, `"message":"厂商规则已保存"`) || !strings.Contains(res.body, `"errorCode":null`) {
		t.Fatalf("PUT 响应: %s", res.body)
	}
	// PUT：引用不存在的厂商 → HTTP 200 + success=false + save_failed（文案逐字对齐）。
	res = call(t, p.saveVendorCatalog, http.MethodPut, `{"vendors":[{"vendorName":"A"}],"rules":[{"vendorName":"B","pattern":"x*"}]}`)
	if res.status != 200 || !strings.Contains(res.body, `"success":false`) ||
		!strings.Contains(res.body, `"message":"保存失败：匹配规则引用了不存在的厂商：B"`) ||
		!strings.Contains(res.body, `"errorCode":"save_failed"`) || strings.Contains(res.body, `"data"`) {
		t.Fatalf("PUT 校验失败: %d %s", res.status, res.body)
	}
	// PUT：JSON null / 空体 → 400 empty_input；语法错误 → 400。
	for _, body := range []string{`null`, ``} {
		if res = call(t, p.saveVendorCatalog, http.MethodPut, body); res.status != 400 ||
			!strings.Contains(res.body, `"message":"厂商规则数据不能为空"`) || !strings.Contains(res.body, `"errorCode":"empty_input"`) {
			t.Fatalf("PUT null 体: %d %s", res.status, res.body)
		}
	}
	if res = call(t, p.saveVendorCatalog, http.MethodPut, `{bad`); res.status != 400 || !strings.Contains(res.body, `"success":false`) {
		t.Fatalf("PUT 非法 JSON: %d %s", res.status, res.body)
	}
	// 非法 regex → 同样走 200 + save_failed。
	res = call(t, p.saveVendorCatalog, http.MethodPut, `{"vendors":[{"vendorName":"A"}],"rules":[{"vendorName":"A","matchType":"regex","pattern":"(unclosed"}]}`)
	if res.status != 200 || !strings.HasPrefix(res.body, `{"success":false,"message":"保存失败：正则规则无效：(unclosed，原因：`) {
		t.Fatalf("PUT 非法 regex: %d %s", res.status, res.body)
	}
	// 再次 GET：读回已保存（校验通过时写入）的目录。
	res = call(t, p.getVendorCatalog, http.MethodGet, "")
	if !strings.Contains(res.body, `"vendorName":"OpenAI"`) || !strings.Contains(res.body, `"pattern":"gpt*"`) {
		t.Fatalf("GET 已保存目录: %s", res.body)
	}
}

func TestPricingEndpoints(t *testing.T) {
	p, _ := newModelsFixture(t)
	// 先存厂商目录，供 GET pricing 填 vendorName。
	if res := call(t, p.saveVendorCatalog, http.MethodPut, `{"vendors":[{"vendorName":"OpenAI","sortOrder":1}],"rules":[{"vendorName":"OpenAI","pattern":"gpt*","priority":1}]}`); res.status != 200 {
		t.Fatalf("准备厂商目录: %d %s", res.status, res.body)
	}
	// PUT：合法（含规范化点：重复 ID、负价、非法汇率）。
	res := call(t, p.saveModelPricing, http.MethodPut, `{"usdToCny":500,"models":[
		{"id":" other ","input":1.50,"output":-2,"cacheRead":0.125},
		{"id":"gpt-x","displayName":"","input":5,"output":25,"cacheRead":0.5},
		{"id":"GPT-X","input":9}]}`)
	if res.status != 200 || !strings.Contains(res.body, `"success":true`) || !strings.Contains(res.body, `"message":"模型价格已保存"`) {
		t.Fatalf("PUT pricing: %d %s", res.status, res.body)
	}
	if strings.Join(topKeys(t, res.body), ",") != "success,message,errorCode" {
		t.Fatalf("PUT pricing 顶层键: %s", res.body)
	}
	// GET：裸对象；按 ID 排序（gpt-x < other）；vendorName 由厂商规则解析；金额保留标度；null 显式输出。
	res = call(t, p.getModelPricing, http.MethodGet, "")
	if res.status != 200 || strings.Contains(res.body, `"success"`) {
		t.Fatalf("GET pricing: %d %s", res.status, res.body)
	}
	if got := topKeys(t, res.body); strings.Join(got, ",") != "usdToCny,models" {
		t.Fatalf("GET pricing 顶层键: %v", got)
	}
	var view struct {
		UsdToCny json.Number      `json:"usdToCny"`
		Models   []map[string]any `json:"models"`
	}
	dec := json.NewDecoder(strings.NewReader(res.body))
	dec.UseNumber() // 数字保留字面量（金额标度）
	if err := dec.Decode(&view); err != nil {
		t.Fatal(err)
	}
	if string(view.UsdToCny) != "100" || len(view.Models) != 2 {
		t.Fatalf("GET pricing: %s", res.body)
	}
	for i, want := range []struct{ id, display, vendor, input string }{{"gpt-x", "gpt-x", "OpenAI", "5"}, {"other", "other", "未分类", "1.50"}} {
		m := view.Models[i]
		if m["id"] != want.id || m["displayName"] != want.display || m["vendorName"] != want.vendor {
			t.Fatalf("models[%d]: %v", i, m)
		}
		if lit, _ := m["input"].(json.Number); string(lit) != want.input {
			t.Fatalf("models[%d].input: %s want %s", i, lit, want.input)
		}
		if _, has := m["offPeak"]; !has {
			t.Fatalf("models[%d] 应显式输出 offPeak: %v", i, m)
		}
		if m["offPeak"] != nil || m["peakWindows"] != nil {
			t.Fatalf("models[%d] offPeak/peakWindows 应为 null: %v", i, m)
		}
		if tz, _ := m["peakTimeZoneOffsetMinutes"].(json.Number); string(tz) != "480" {
			t.Fatalf("models[%d] 时区缺省: %v", i, m)
		}
	}
	if !strings.Contains(res.body, `"output":0,`) || strings.Contains(res.body, `"output":0.0,`) {
		t.Fatalf("负价归零应为 0: %s", res.body)
	}
	// 字段序对齐 .NET：id, displayName, vendorName, input, output, cacheRead, cacheWrite, offPeak, peakWindows, peakTimeZoneOffsetMinutes
	start := strings.Index(res.body, `{"id":`)
	entry := res.body[start : strings.Index(res.body, "},")+1]
	if got := topKeys(t, entry); strings.Join(got, ",") != "id,displayName,vendorName,input,output,cacheRead,cacheWrite,offPeak,peakWindows,peakTimeZoneOffsetMinutes" {
		t.Fatalf("条目键序: %v", got)
	}
	// PUT：models:null → 业务失败（对齐 .NET 空引用被 SavePricing 的 catch 转成 save_failed）；null 体 → 400。
	res = call(t, p.saveModelPricing, http.MethodPut, `{"usdToCny":2,"models":null}`)
	if res.status != 200 || !strings.Contains(res.body, `"success":false`) || !strings.Contains(res.body, `"errorCode":"save_failed"`) {
		t.Fatalf("PUT models:null: %d %s", res.status, res.body)
	}
	for _, body := range []string{`null`, ``} {
		if res = call(t, p.saveModelPricing, http.MethodPut, body); res.status != 400 ||
			!strings.Contains(res.body, `"message":"价格数据不能为空"`) || !strings.Contains(res.body, `"errorCode":"empty_input"`) {
			t.Fatalf("PUT null 体: %d %s", res.status, res.body)
		}
	}
	// 非法字段类型 → 400（对齐 [ApiController] 的自动 400）。
	if res = call(t, p.saveModelPricing, http.MethodPut, `{"models":[{"id":"x","input":"1.5"}]}`); res.status != 400 {
		t.Fatalf("PUT 类型错误: %d %s", res.status, res.body)
	}
	// 保存失败不影响上一次成功的价格表。
	if res = call(t, p.getModelPricing, http.MethodGet, ""); !strings.Contains(res.body, `"id":"gpt-x"`) {
		t.Fatalf("失败后应保留上一次价格表: %s", res.body)
	}
}

func TestListModelsGrouping(t *testing.T) {
	p, _ := newModelsFixture(t)
	ctx := context.Background()
	w := p.d.Writer
	for _, name := range []string{"gpt-4o", "claude-3", "zzz-custom", "GPT-5"} {
		if _, err := w.ExecContext(ctx, `INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
			VALUES (?, ?, ?, 'Chat', '', 'none', 1, ?)`, strings.ToLower(name)+"-id", name, name, domain.FormatDbTime(time.Now())); err != nil {
			t.Fatal(err)
		}
	}
	// 站点：启用 / 停用；映射：gpt-4o 三条（启用站+启用映射、启用站+停用映射、停用站+启用映射）；GPT-5 一条启用。
	for _, s := range []struct {
		id      string
		enabled int
	}{{"site-on", 1}, {"site-off", 0}} {
		if _, err := w.ExecContext(ctx, `INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, ClientEmulation, IsEnabled,
			SupportsOpenAi, SupportsAnthropic, SupportsResponses, CreatedAt) VALUES (?, ?, 'https://x.test', 'auto', 'k', 'openai', 'none', ?, 1, 0, 1, ?)`,
			s.id, s.id, s.enabled, domain.FormatDbTime(time.Now())); err != nil {
			t.Fatal(err)
		}
	}
	mapping := func(id, site, model string, enabled int) {
		// (SiteId, RemoteModelName) 唯一：远端模型名取映射 Id。
		if _, err := w.ExecContext(ctx, `INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation)
			VALUES (?, ?, ?, ?, 'Unknown', 0, ?, 'none')`, id, site, model, id, enabled); err != nil {
			t.Fatal(err)
		}
	}
	mapping("m1", "site-on", "gpt-4o-id", 1)
	mapping("m2", "site-on", "gpt-4o-id", 0)
	mapping("m3", "site-off", "gpt-4o-id", 1)
	mapping("m4", "site-on", "gpt-5-id", 1)
	if res := call(t, p.saveVendorCatalog, http.MethodPut, `{"vendors":[{"vendorName":"Anthropic","sortOrder":2,"headerBackground":"#ant"},{"vendorName":"OpenAI","sortOrder":1,"iconSvgBody":"<svg viewBox=\"0 0 1 1\"><p/></svg>"}],"rules":[{"vendorName":"openai","pattern":"gpt*","priority":1},{"vendorName":"Anthropic","pattern":"claude*","priority":2}]}`); res.status != 200 {
		t.Fatalf("厂商目录: %s", res.body)
	}
	res := call(t, p.listModels, http.MethodGet, "")
	if res.status != 200 {
		t.Fatalf("list: %d %s", res.status, res.body)
	}
	// ApiResponse<T> 键序：success / message / errorCode(null) / data。
	if got := topKeys(t, res.body); strings.Join(got, ",") != "success,message,errorCode,data" {
		t.Fatalf("顶层键序: %v", got)
	}
	if !strings.HasPrefix(res.body, `{"success":true,"message":null,"errorCode":null,"data":{"vendorGroups":[`) {
		t.Fatalf("响应前缀: %s", res.body[:80])
	}
	var env struct {
		Data struct {
			VendorGroups []vendorGroup `json:"vendorGroups"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(res.body), &env); err != nil {
		t.Fatal(err)
	}
	groups := env.Data.VendorGroups
	if len(groups) != 3 {
		t.Fatalf("分组数: %d %s", len(groups), res.body)
	}
	if groups[0].VendorName != "OpenAI" || groups[0].IconSvgBody != `<svg viewBox="0 0 1 1"><p/></svg>` || len(groups[0].Models) != 2 ||
		groups[0].Models[0].ModelName != "gpt-4o" || groups[0].Models[0].SiteCount != 1 || groups[0].Models[1].ModelName != "GPT-5" || groups[0].Models[1].SiteCount != 1 {
		t.Fatalf("OpenAI 组: %+v", groups[0])
	}
	if groups[1].VendorName != "Anthropic" || groups[1].HeaderBackground != "#ant" || len(groups[1].Models) != 1 {
		t.Fatalf("Anthropic 组: %+v", groups[1])
	}
	if groups[2].VendorName != "未分类" || len(groups[2].Models) != 1 || groups[2].Models[0].ModelName != "zzz-custom" {
		t.Fatalf("未分类组: %+v", groups[2])
	}
	// 组内条目键序与字段集。
	item := res.body[strings.Index(res.body, `{"id":`):]
	item = item[:strings.Index(item, "}")+1]
	if got := topKeys(t, item); strings.Join(got, ",") != "id,modelName,displayName,isEnabled,overrideReasoningEffort,compatibilityProfileId,siteCount,clientEmulation,extraHeadersJson" {
		t.Fatalf("条目键: %v", got)
	}
	if !strings.Contains(item, `"compatibilityProfileId":null`) {
		t.Fatalf("可空字段应显式 null: %s", item)
	}
	if groups[0].Models[0].ClientEmulation != domain.EmulationNone || groups[0].Models[0].ExtraHeadersJson != "" {
		t.Fatalf("默认模拟与扩展头字段异常: %+v", groups[0].Models[0])
	}

	// 验证自定义 ClientEmulation 与 ExtraHeadersJson 原样返回。
	if _, err := w.ExecContext(ctx, `UPDATE ModelLibraryItems SET ClientEmulation = ?, ExtraHeadersJson = ? WHERE Id = ?`,
		"MyCustomProfile", `{"X-Test":"1"}`, "claude-3-id"); err != nil {
		t.Fatal(err)
	}
	resCustom := call(t, p.listModels, http.MethodGet, "")
	if resCustom.status != 200 {
		t.Fatalf("list custom: %d %s", resCustom.status, resCustom.body)
	}
	var envCustom struct {
		Data struct {
			VendorGroups []vendorGroup `json:"vendorGroups"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(resCustom.body), &envCustom); err != nil {
		t.Fatal(err)
	}
	claudeItem := envCustom.Data.VendorGroups[1].Models[0]
	if claudeItem.ClientEmulation != "MyCustomProfile" || claudeItem.ExtraHeadersJson != `{"X-Test":"1"}` {
		t.Fatalf("自定义模拟与扩展头未返回: %+v", claudeItem)
	}
}
