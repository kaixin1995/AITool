package sqlmigrations

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// AdminAPI SQL 迁移管理路由。
type AdminAPI struct {
	runner *Runner
	meta   *metadata.Cache
}

func (a *AdminAPI) Mount(r chi.Router) {
	r.Get("/", a.list)
	r.Post("/{fileName}/execute", a.execute)
}

func (a *AdminAPI) enabled(ctx context.Context) bool {
	if a.meta == nil {
		return true
	}
	rt, err := a.meta.GetRuntimeSettings(ctx)
	if err != nil || rt == nil {
		return false
	}
	return rt.DeveloperFeaturesEnabled && rt.DeveloperSqlMigrationsEnabled
}

func (a *AdminAPI) list(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	scripts, err := a.runner.ListScripts(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
		return
	}
	_, statErr := os.Stat(a.runner.ScriptsDir)
	writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"directory":       a.runner.ScriptsDir,
		"directoryExists": statErr == nil,
		"scripts":         scripts,
	}))
}

func (a *AdminAPI) execute(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var in struct {
		Password string `json:"password"`
		DryRun   *bool  `json:"dryRun"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil || strings.TrimSpace(in.Password) == "" {
		writeJSON(w, http.StatusBadRequest, domain.Failure("请输入管理员密码", "password_required"))
		return
	}
	dryRun := true
	if in.DryRun != nil {
		dryRun = *in.DryRun
	}
	fileName := chi.URLParam(r, "fileName")
	res, err := a.runner.Execute(r.Context(), fileName, in.Password, dryRun, crypto.ExtractClientIP(r))
	if err != nil {
		if errors.Is(err, errNotFound) {
			writeJSON(w, http.StatusNotFound, domain.Failure(strings.TrimPrefix(err.Error(), "script_not_found: "), "script_not_found"))
			return
		}
		writeJSON(w, http.StatusBadRequest, domain.Failure(strings.TrimPrefix(err.Error(), "execution_rejected: "), "execution_rejected"))
		return
	}
	msg := "执行完成"
	if dryRun {
		msg = "试运行完成（已回滚）"
	}
	writeJSON(w, http.StatusOK, domain.OK[any](res, msg))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Deps SQL 迁移子插件依赖。
type Deps struct {
	ScriptsDir  string
	Reader      *sql.DB
	Writer      *sql.DB
	Metadata    *metadata.Cache
	VerifyPass  PasswordVerifier
	RateLimiter *crypto.LoginRateLimitService
	Logger      *slog.Logger
}

// Plugin SQL 迁移脚本管理子插件。
type Plugin struct {
	runner *Runner
	admin  *AdminAPI
}

func NewPlugin(d Deps) *Plugin {
	if strings.TrimSpace(d.ScriptsDir) == "" {
		d.ScriptsDir = "sql-migrations"
	}
	if d.RateLimiter == nil {
		d.RateLimiter = crypto.NewLoginRateLimitService()
	}
	r := &Runner{
		ScriptsDir:  d.ScriptsDir,
		Reader:      d.Reader,
		Writer:      d.Writer,
		VerifyPass:  d.VerifyPass,
		RateLimiter: d.RateLimiter,
		Logger:      d.Logger,
	}
	return &Plugin{runner: r, admin: &AdminAPI{runner: r, meta: d.Metadata}}
}

func (p *Plugin) Runner() *Runner { return p.runner }

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:       PluginID,
		Name:     "SQL 迁移脚本安全执行器",
		Version:  "1.0.0",
		Category: pluginsdk.CategoryDevTools,
		Capabilities: []pluginsdk.Capability{
			pluginsdk.CapStorageRead,
			pluginsdk.CapStorageWrite,
			pluginsdk.CapAdminRoutes,
		},
		DefaultEnabled: true,
		Description:    "列出本地 sql-migrations/*.sql，支持密码二次校验、防爆破、Dry-Run 事务回滚与审计日志。",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: AdminPrefix, Mount: p.admin.Mount})
	return nil
}

func (p *Plugin) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (p *Plugin) Reload(context.Context, json.RawMessage) error  { return nil }
func (p *Plugin) Stop(context.Context) error                     { return nil }

var _ pluginsdk.Plugin = (*Plugin)(nil)
