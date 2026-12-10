package core

// G2.2 模型库列表 / 厂商目录 / 价格表端点，逐条对齐 ModelsApiController 的 List、GetVendorCatalog、
// SaveVendorCatalog、GetPricing、SavePricing。厂商目录与价格表的加载/归一化/校验由
// internal/vendorcatalog、internal/pricing 承载（各自有 .NET 黄金向量）。
//
// 响应形态（红线 3）：
//   - GET vendor-catalog、GET pricing 返回**裸对象**（控制器直接 Ok(view)，无 ApiResponse 包装）
//   - 保存类：业务失败走 HTTP 200 + success=false（ApiResponse.Fail(...)，无 data 键）
//   - 请求体为 JSON null → 400 + empty_input；JSON 语法/类型错误 → 400

import (
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/internal/vendorcatalog"
)

// localDataDir 本地 JSON 文件（厂商目录 / 价格表）所在目录。.NET 取可执行文件目录（BaseDirectory）；
// Go 单文件部署时以工作目录为准，宿主可通过 Deps.Pricing / Deps.VendorCatalog 注入显义配置的服务。
func localDataDir() string { return "." }

func (p *Plugin) pricingSvc() *pricing.Service {
	if p.d.Pricing != nil {
		return p.d.Pricing
	}
	p.pricingOnce.Do(func() {
		svc := pricing.NewDefault(localDataDir(), nil)
		// 全新部署：模板文件缺失时用内嵌的 .NET 源码模板兜底（已存在的运行时文件照常优先）。
		svc.SetEmbeddedTemplate(pricing.DefaultTemplate)
		p.pricingLazy = svc
	})
	return p.pricingLazy
}

func (p *Plugin) vendorSvc() *vendorcatalog.Service {
	if p.d.VendorCatalog != nil {
		return p.d.VendorCatalog
	}
	p.vendorOnce.Do(func() {
		svc := vendorcatalog.NewDefault(localDataDir())
		svc.SetEmbeddedTemplate(vendorcatalog.DefaultTemplate)
		p.vendorLazy = svc
	})
	return p.vendorLazy
}

// bodyState [FromBody] 绑定结果。
type bodyState int

const (
	bodyOK      bodyState = iota
	bodyInvalid           // JSON 语法/类型错误（已写 400 响应）
	bodyNull              // 请求体为空或 JSON null 字面量 → 模型为 null
)

// bindBody 对齐 [ApiController] + [FromBody]：无法反序列化 → 400；空体 / JSON null → bodyNull。
func bindBody(w http.ResponseWriter, r *http.Request, dest any) bodyState {
	defer func() { _ = r.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		fail(w, http.StatusBadRequest, "请求体格式错误", domain.ErrInvalidBody)
		return bodyInvalid
	}
	switch strings.TrimSpace(string(data)) {
	case "", "null":
		return bodyNull
	}
	if err := json.Unmarshal(data, dest); err != nil {
		fail(w, http.StatusBadRequest, "请求体格式错误", domain.ErrInvalidBody)
		return bodyInvalid
	}
	return bodyOK
}

// ---- 模型库列表（按厂商分组）----

type modelListItem struct {
	Id                      string  `json:"id"`
	ModelName               string  `json:"modelName"`
	DisplayName             string  `json:"displayName"`
	IsEnabled               bool    `json:"isEnabled"`
	OverrideReasoningEffort string  `json:"overrideReasoningEffort"`
	CompatibilityProfileId  *string `json:"compatibilityProfileId"`
	SiteCount               int     `json:"siteCount"`
	ClientEmulation         string  `json:"clientEmulation"`
	ExtraHeadersJson        string  `json:"extraHeadersJson"`
}

type vendorGroup struct {
	VendorName       string          `json:"vendorName"`
	IconSvgBody      string          `json:"iconSvgBody"`
	HeaderBackground string          `json:"headerBackground"`
	Models           []modelListItem `json:"models"`
}

// listModels GET / —— 模型按 ModelName 排序；SiteCount 仅统计「映射启用 AND 站点启用」；
// 按厂商（忽略大小写）分组，组间按厂商 SortOrder、VendorName 排序，组内按 modelName 忽略大小写排序。
func (p *Plugin) listModels(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	catalog, err := p.vendorSvc().GetOrCreate(ctx)
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	var models []domain.ModelLibraryItem
	if err := storage.QueryAll(ctx, p.d.Reader, &models, `1=1 ORDER BY ModelName`); err != nil {
		fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	siteCounts := map[string]int{}
	rows, err := p.d.Reader.QueryContext(ctx, `SELECT LOWER(m.ModelLibraryItemId), COUNT(*) FROM SiteModelMappings m
		JOIN Sites s ON LOWER(s.Id) = LOWER(m.SiteId) WHERE m.IsEnabled = 1 AND s.IsEnabled = 1 GROUP BY LOWER(m.ModelLibraryItemId)`)
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
			return
		}
		siteCounts[strings.ToLower(id)] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}

	resolver := vendorcatalog.NewResolver(catalog)
	type keyed struct {
		def     vendorcatalog.Definition
		items   []modelListItem
		defined bool
	}
	order := []string{}
	groups := map[string]*keyed{}
	for _, m := range models {
		v, err := resolver.Resolve(m.ModelName)
		if err != nil {
			fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
			return
		}
		if v.VendorName == vendorcatalog.UncategorizedVendorName && p.d.ExtraVendorResolver != nil {
			if ov, ok := p.d.ExtraVendorResolver(m.ModelName); ok && ov.VendorName != "" {
				v = ov
			}
		}
		item := modelListItem{
			Id: m.Id, ModelName: m.ModelName, DisplayName: m.DisplayName, IsEnabled: m.IsEnabled,
			OverrideReasoningEffort: m.OverrideReasoningEffort, CompatibilityProfileId: m.CompatibilityProfileId,
			SiteCount:        siteCounts[strings.ToLower(m.Id)],
			ClientEmulation:  metadata.NormalizeEmulationPreservingCustom(m.ClientEmulation),
			ExtraHeadersJson: deref(m.ExtraHeadersJson),
		}
		// GroupBy(x => x.vendor, 忽略厂商名大小写)：以组键（首个出现的厂商定义）为准。
		key := strings.ToLower(v.VendorName)
		g, ok := groups[key]
		if !ok {
			g = &keyed{def: v}
			groups[key] = g
			order = append(order, key)
		}
		g.items = append(g.items, item)
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := groups[order[i]].def, groups[order[j]].def
		if a.SortOrder != b.SortOrder {
			return a.SortOrder < b.SortOrder
		}
		return strings.ToLower(a.VendorName) < strings.ToLower(b.VendorName)
	})
	out := make([]vendorGroup, 0, len(order))
	for _, key := range order {
		g := groups[key]
		items := make([]modelListItem, len(g.items))
		copy(items, g.items)
		sort.SliceStable(items, func(i, j int) bool {
			return strings.ToLower(items[i].ModelName) < strings.ToLower(items[j].ModelName)
		})
		out = append(out, vendorGroup{
			VendorName: g.def.VendorName, IconSvgBody: g.def.IconSvgBody, HeaderBackground: g.def.HeaderBackground, Models: items,
		})
	}
	ok(w, map[string]any{"vendorGroups": out}, "")
}

// ---- 厂商目录 ----

// getVendorCatalog GET /vendor-catalog —— 裸对象（控制器直接 Ok(catalog)）。解析失败 → 500（未处理异常）。
func (p *Plugin) getVendorCatalog(w http.ResponseWriter, r *http.Request) {
	c, err := p.vendorSvc().GetOrCreate(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// saveVendorCatalog PUT /vendor-catalog —— 校验失败走 HTTP 200 + success=false。
func (p *Plugin) saveVendorCatalog(w http.ResponseWriter, r *http.Request) {
	var in vendorcatalog.Catalog
	switch bindBody(w, r, &in) {
	case bodyInvalid:
		return
	case bodyNull:
		fail(w, http.StatusBadRequest, "厂商规则数据不能为空", "empty_input")
		return
	}
	if _, err := p.vendorSvc().Save(r.Context(), in); err != nil {
		writeJSON(w, http.StatusOK, domain.Failure("保存失败："+err.Error(), "save_failed"))
		return
	}
	writeJSON(w, http.StatusOK, domain.Status("厂商规则已保存"))
}

// ---- 价格表 ----

// getModelPricing GET /pricing —— 裸对象；条目附带按厂商规则解析出的 vendorName，便于前端分组过滤。
func (p *Plugin) getModelPricing(w http.ResponseWriter, r *http.Request) {
	c := p.pricingSvc().Catalog(r.Context())
	vendorCatalog, err := p.vendorSvc().GetOrCreate(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	resolver := vendorcatalog.NewResolver(vendorCatalog)
	view := pricing.Catalog{UsdToCny: c.UsdToCny, Models: make([]pricing.PriceEntry, len(c.Models))}
	copy(view.Models, c.Models)
	for i := range view.Models {
		v, err := resolver.Resolve(view.Models[i].Id)
		if err != nil {
			fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
			return
		}
		name := v.VendorName
		view.Models[i].VendorName = &name
	}
	writeJSON(w, http.StatusOK, view)
}

// saveModelPricing PUT /pricing —— 校验 + 写入 model-pricing.json + 立即刷新计价缓存。
func (p *Plugin) saveModelPricing(w http.ResponseWriter, r *http.Request) {
	var in pricing.Catalog
	switch bindBody(w, r, &in) {
	case bodyInvalid:
		return
	case bodyNull:
		fail(w, http.StatusBadRequest, "价格数据不能为空", "empty_input")
		return
	}
	if _, err := p.pricingSvc().SaveCatalog(r.Context(), in); err != nil {
		writeJSON(w, http.StatusOK, domain.Failure("保存失败："+err.Error(), "save_failed"))
		return
	}
	writeJSON(w, http.StatusOK, domain.Status("模型价格已保存"))
}
