package enhancements

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

const AdminRoutePrefix = "/api/admin/gateway-enhancements"

// AdminAPI 网关增强管理端点（/api/admin/gateway-enhancements/*）。
type AdminAPI struct {
	Settings *SettingsStore
	Reader   *sql.DB
	Writer   *sql.DB
	Now      func() time.Time
}

func (a *AdminAPI) Mount(r chi.Router) {
	r.Get("/", a.get)
	r.Get("/status", a.status)
	r.Post("/", a.save)
	r.Get("/budgets", a.budgets)
}

func (a *AdminAPI) nowUTC() time.Time {
	if a.Now != nil {
		return a.Now().UTC()
	}
	return time.Now().UTC()
}

func (a *AdminAPI) get(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.Settings.Current().masked())
}

func (a *AdminAPI) status(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"configurationError": a.Settings.LoadError(),
	})
}

func (a *AdminAPI) save(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 2*1024*1024))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "读取配置失败"})
		return
	}
	var opts GatewayEnhancementOptions
	if err := json.Unmarshal(raw, &opts); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "配置格式无效"})
		return
	}
	if opts.Budgets == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "预算配置不能为 null。"})
		return
	}
	if opts.ToolAllowedKeyIDs == nil {
		opts.ToolAllowedKeyIDs = []string{}
	}
	if opts.McpServers == nil {
		opts.McpServers = []GatewayMcpServer{}
	}
	if opts.VisionTargetRoutes == nil {
		opts.VisionTargetRoutes = []string{}
	}
	for _, s := range opts.McpServers {
		if s.AllowedKeyIDs == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "预算和 MCP 配置不能为 null。"})
			return
		}
	}

	prev := a.Settings.Current()
	if opts.SearchAPIKey == maskValue {
		opts.SearchAPIKey = prev.SearchAPIKey
	}
	for i := range opts.McpServers {
		if opts.McpServers[i].APIKey == maskValue {
			var found *GatewayMcpServer
			for j := range prev.McpServers {
				if prev.McpServers[j].Name == opts.McpServers[i].Name {
					found = &prev.McpServers[j]
					break
				}
			}
			if found == nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"message": "修改 MCP 服务名称后请重新填写密钥。"})
				return
			}
			opts.McpServers[i].APIKey = found.APIKey
		}
	}

	validKeys := make(map[string]struct{})
	if a.Reader != nil {
		rows, qerr := a.Reader.QueryContext(r.Context(), `SELECT Id FROM ProxyAccessKeys`)
		if qerr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"message": qerr.Error()})
			return
		}
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				validKeys[strings.ToLower(strings.TrimSpace(id))] = struct{}{}
			}
		}
		_ = rows.Close()
	}

	inPrevTools := sliceToLowerSet(prev.ToolAllowedKeyIDs)
	for _, id := range opts.ToolAllowedKeyIDs {
		norm := strings.ToLower(strings.TrimSpace(id))
		if _, ok := validKeys[norm]; !ok {
			if _, old := inPrevTools[norm]; !old {
				writeJSON(w, http.StatusBadRequest, map[string]string{"message": "配置引用了不存在的访问密钥。"})
				return
			}
		}
	}
	prevBudgetKeys := map[string]struct{}{}
	for _, b := range prev.Budgets {
		prevBudgetKeys[strings.ToLower(strings.TrimSpace(b.KeyID))] = struct{}{}
	}
	for _, b := range opts.Budgets {
		norm := strings.ToLower(strings.TrimSpace(b.KeyID))
		if _, ok := validKeys[norm]; !ok {
			if _, old := prevBudgetKeys[norm]; !old {
				writeJSON(w, http.StatusBadRequest, map[string]string{"message": "配置引用了不存在的访问密钥。"})
				return
			}
		}
	}
	for _, srv := range opts.McpServers {
		prevSrvKeys := map[string]struct{}{}
		for _, p := range prev.McpServers {
			if p.Name == srv.Name {
				prevSrvKeys = sliceToLowerSet(p.AllowedKeyIDs)
				break
			}
		}
		for _, id := range srv.AllowedKeyIDs {
			norm := strings.ToLower(strings.TrimSpace(id))
			if _, ok := validKeys[norm]; !ok {
				if _, old := prevSrvKeys[norm]; !old {
					writeJSON(w, http.StatusBadRequest, map[string]string{"message": "配置引用了不存在的访问密钥。"})
					return
				}
			}
		}
	}

	opts.ToolAllowedKeyIDs = filterExistingKeys(opts.ToolAllowedKeyIDs, validKeys)
	keptBudgets := make([]GatewayKeyBudget, 0, len(opts.Budgets))
	for _, b := range opts.Budgets {
		if _, ok := validKeys[strings.ToLower(strings.TrimSpace(b.KeyID))]; ok {
			keptBudgets = append(keptBudgets, b)
		}
	}
	opts.Budgets = keptBudgets
	for i := range opts.McpServers {
		opts.McpServers[i].AllowedKeyIDs = filterExistingKeys(opts.McpServers[i].AllowedKeyIDs, validKeys)
	}

	rev := opts.Revision
	saved, err := a.Settings.Save(r.Context(), opts, &rev)
	if err != nil {
		if errors.Is(err, errRevision) {
			writeJSON(w, http.StatusConflict, map[string]string{"message": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	masked := saved.masked()
	writeJSON(w, http.StatusOK, map[string]any{
		"saved":         true,
		"revision":      masked.Revision,
		"configuration": masked,
	})
}

func (a *AdminAPI) budgets(w http.ResponseWriter, r *http.Request) {
	opts := a.Settings.Current()
	retainDays := opts.MetricsRetentionDays
	if retainDays < 32 {
		retainDays = 32
	}
	nowUTC := a.nowUTC()
	if a.Writer != nil {
		retainAfter := UTCTicksOf(nowUTC.AddDate(0, 0, -retainDays))
		_, _ = a.Writer.ExecContext(r.Context(), `DELETE FROM GatewayRequestMetrics WHERE StartedUtcTicks < ?`, retainAfter)
	}

	type budgetView struct {
		KeyID            string  `json:"keyId"`
		Period           string  `json:"period"`
		TokenLimit       int64   `json:"tokenLimit"`
		CostLimitUsd     float64 `json:"costLimitUsd"`
		UsedTokens       int64   `json:"usedTokens"`
		UsedCostUsd      float64 `json:"usedCostUsd"`
		HasUnpricedUsage bool    `json:"hasUnpricedUsage"`
	}
	out := make([]budgetView, 0, len(opts.Budgets))
	for _, b := range opts.Budgets {
		startTicks := UTCTicksOf(WindowStart(b.Period, nowUTC))
		tok, cost, unpriced, _ := QueryWindowUsage(r.Context(), a.Reader, b.KeyID, startTicks)
		out = append(out, budgetView{
			KeyID:            b.KeyID,
			Period:           b.Period,
			TokenLimit:       b.TokenLimit,
			CostLimitUsd:     b.CostLimitUsd.Float64(),
			UsedTokens:       tok,
			UsedCostUsd:      cost.Float64(),
			HasUnpricedUsage: unpriced,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func sliceToLowerSet(items []string) map[string]struct{} {
	m := make(map[string]struct{}, len(items))
	for _, v := range items {
		m[strings.ToLower(strings.TrimSpace(v))] = struct{}{}
	}
	return m
}

func filterExistingKeys(items []string, valid map[string]struct{}) []string {
	out := make([]string, 0, len(items))
	for _, v := range items {
		if _, ok := valid[strings.ToLower(strings.TrimSpace(v))]; ok {
			out = append(out, v)
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
