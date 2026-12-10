package egress

// G5.1 插件装配：管理端点（proxy-profiles + oauth/network-policies）与内核接线。
// 开关：DeveloperFeaturesEnabled && DeveloperProxyProfilesEnabled（proxy-profiles 面）
// / DeveloperProxyProfilesEnabled（network-policies 面，capabilities 只看后者）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// PluginManifest 插件元信息。
func PluginManifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID: "aitool.network.egress", Name: "账号出口网络", Version: "1.0.0",
		Category:       pluginsdk.CategoryAdmin,
		Dependencies:   []pluginsdk.PluginDep{{ID: "aitool.storage.sqlite"}},
		Capabilities:   []pluginsdk.Capability{pluginsdk.CapAdminRoutes, pluginsdk.CapNetworkOutbound, pluginsdk.CapStorageRead, pluginsdk.CapStorageWrite, pluginsdk.CapSecretsRead},
		DefaultEnabled: true,
		Description:    "三态出口网络（默认/直连/代理方案）：隔离传输池 + 策略存储 + Fail-Closed 解析",
	}
}

// Plugin 出口网络插件。
type Plugin struct {
	store     *PolicyStore
	secrets   *SecretService
	transport *TransportPool
	factory   *ClientFactory
	log       *slog.Logger
}

// New 组装插件核心（store 依赖宿主存储）。
func New(store *PolicyStore, secrets *SecretService, capacity int) (*Plugin, error) {
	if capacity <= 0 {
		capacity = DefaultTransportCapacity
	}
	pool, err := NewTransportPool(capacity)
	if err != nil {
		return nil, err
	}
	return &Plugin{
		store:     store,
		secrets:   secrets,
		transport: pool,
		factory:   &ClientFactory{Resolver: store, Transport: pool},
	}, nil
}

// Manifest 实现 pluginsdk.Plugin。
func (p *Plugin) Manifest() pluginsdk.PluginManifest { return PluginManifest() }

// Register 登记管理端路由。
func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: "/api/admin/developer/proxy-profiles", Mount: p.mountProxyProfiles})
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: "/api/admin/oauth/network-policies", Mount: p.mountNetworkPolicies})
	return nil
}

// Start 记录运行时日志。
func (p *Plugin) Start(ctx context.Context, rt pluginsdk.Runtime) error {
	p.log = rt.Logger()
	_ = p.log
	return nil
}

// Reload 配置热更（当前无插件级配置）。
func (p *Plugin) Reload(ctx context.Context, cfg json.RawMessage) error { return nil }

// Stop 停池。
func (p *Plugin) Stop(ctx context.Context) error {
	p.transport.Stop()
	return nil
}

// Transport 暴露池（宿主装配 UpstreamTransportPlugin 用）。
func (p *Plugin) Transport() *TransportPool { return p.transport }

// Factory 暴露工厂。
func (p *Plugin) Factory() *ClientFactory { return p.factory }

// Store 暴露策略存储。
func (p *Plugin) Store() *PolicyStore { return p.store }

// ---- 开关 ----

func (p *Plugin) developerFeaturesEnabled(ctx context.Context) bool {
	var settings domain.SystemRuntimeSettings
	if _, err := storage.QueryFirst(ctx, p.store.Reader, &settings, "Id = 1"); err != nil {
		return false
	}
	return settings.DeveloperFeaturesEnabled
}

func (p *Plugin) proxyProfilesEnabled(ctx context.Context) bool {
	var settings domain.SystemRuntimeSettings
	if _, err := storage.QueryFirst(ctx, p.store.Reader, &settings, "Id = 1"); err != nil {
		return false
	}
	return settings.DeveloperProxyProfilesEnabled
}

func (p *Plugin) oauthFeaturesEnabled(ctx context.Context) bool {
	var settings domain.SystemRuntimeSettings
	if _, err := storage.QueryFirst(ctx, p.store.Reader, &settings, "Id = 1"); err != nil {
		return false
	}
	return settings.CodexFeaturesEnabled
}

// ---- proxy-profiles 端点 ----

func (p *Plugin) mountProxyProfiles(r chi.Router) {
	r.Get("/", p.listProfiles)
	r.Get("/{id}", p.getProfile)
	r.Post("/", p.createProfile)
	r.Put("/{id}", p.updateProfile)
	r.Delete("/{id}", p.deleteProfile)
	r.Post("/test", p.testProfile)
}

func profileToResponse(row ProxyProfileRow) map[string]any {
	// 纵深防御：迁移前行绝不回 URL userinfo。
	endpoint, legacy, _ := TryNormalizeProxyURL(row.ProxyURL)
	configurationError := row.ConfigurationError
	if configurationError != nil && *configurationError != "" {
		// 对外只暴露 invalid_legacy_proxy_endpoint 语义（.NET ToResponse 固化）。
		configurationError = strPtr("invalid_legacy_proxy_endpoint")
	}
	hasCreds := HasCredentialsRow(row) || legacy != nil
	return map[string]any{
		"id":                 strings.ToLower(row.ID),
		"key":                row.Key,
		"name":               row.Name,
		"proxyUrl":           endpoint,
		"hasCredentials":     hasCreds,
		"revision":           row.Revision,
		"configurationError": configurationError,
		"description":        row.Description,
		"isEnabled":          row.IsEnabled,
		"sortOrder":          row.SortOrder,
		"createdAt":          row.CreatedAt,
		"updatedAt":          row.UpdatedAt,
	}
}

func (p *Plugin) loadProfileRow(ctx context.Context, id string) (*ProxyProfileRow, error) {
	var row ProxyProfileRow
	err := p.store.Reader.QueryRowContext(ctx,
		"SELECT Id, [Key], Name, ProxyUrl, Revision, ProtectedUsername, ProtectedPassword, ConfigurationError, ProtectedLegacyConfiguration, Description, IsEnabled, SortOrder, CreatedAt, UpdatedAt FROM ProxyProfiles WHERE Id=? COLLATE NOCASE",
		id).Scan(&row.ID, &row.Key, &row.Name, &row.ProxyURL, &row.Revision,
		&row.ProtectedUsername, &row.ProtectedPassword, &row.ConfigurationError,
		&row.ProtectedLegacyConfiguration, &row.Description, &row.IsEnabled, &row.SortOrder,
		&row.CreatedAt, &row.UpdatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

func (p *Plugin) listProfiles(w http.ResponseWriter, r *http.Request) {
	if !p.developerFeaturesEnabled(r.Context()) || !p.proxyProfilesEnabled(r.Context()) {
		http.NotFound(w, r)
		return
	}
	rows, err := p.store.Reader.QueryContext(r.Context(),
		"SELECT Id, [Key], Name, ProxyUrl, Revision, ProtectedUsername, ProtectedPassword, ConfigurationError, ProtectedLegacyConfiguration, Description, IsEnabled, SortOrder, CreatedAt, UpdatedAt FROM ProxyProfiles ORDER BY SortOrder, Name")
	if err != nil {
		fail(w, http.StatusInternalServerError, "读取代理方案失败", "storage_error")
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var row ProxyProfileRow
		if err := rows.Scan(&row.ID, &row.Key, &row.Name, &row.ProxyURL, &row.Revision,
			&row.ProtectedUsername, &row.ProtectedPassword, &row.ConfigurationError,
			&row.ProtectedLegacyConfiguration, &row.Description, &row.IsEnabled, &row.SortOrder,
			&row.CreatedAt, &row.UpdatedAt); err != nil {
			fail(w, http.StatusInternalServerError, "读取代理方案失败", "storage_error")
			return
		}
		out = append(out, profileToResponse(row))
	}
	okData(w, out)
}

func (p *Plugin) getProfile(w http.ResponseWriter, r *http.Request) {
	if !p.developerFeaturesEnabled(r.Context()) || !p.proxyProfilesEnabled(r.Context()) {
		http.NotFound(w, r)
		return
	}
	row, err := p.loadProfileRow(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		fail(w, http.StatusInternalServerError, "读取代理方案失败", "storage_error")
		return
	}
	if row == nil {
		fail(w, http.StatusNotFound, "代理方案不存在", "proxy_not_found")
		return
	}
	okData(w, profileToResponse(*row))
}

func (p *Plugin) createProfile(w http.ResponseWriter, r *http.Request) {
	if !p.developerFeaturesEnabled(r.Context()) || !p.proxyProfilesEnabled(r.Context()) {
		http.NotFound(w, r)
		return
	}
	var payload struct {
		Key              string  `json:"key"`
		Name             string  `json:"name"`
		ProxyURL         string  `json:"proxyUrl"`
		Description      *string `json:"description"`
		IsEnabled        bool    `json:"isEnabled"`
		SortOrder        int     `json:"sortOrder"`
		CredentialAction *string `json:"credentialAction"`
		Username         *string `json:"username"`
		Password         *string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		fail(w, http.StatusBadRequest, "请求体解析失败", "invalid_input")
		return
	}
	if strings.TrimSpace(payload.Key) == "" || strings.TrimSpace(payload.Name) == "" || strings.TrimSpace(payload.ProxyURL) == "" {
		fail(w, http.StatusBadRequest, "方案标识 Key、名称和代理地址不能为空", "invalid_input")
		return
	}
	key := strings.TrimSpace(payload.Key)
	var existing int
	_ = p.store.Reader.QueryRowContext(r.Context(), "SELECT COUNT(1) FROM ProxyProfiles WHERE [Key]=?", key).Scan(&existing)
	if existing > 0 {
		fail(w, http.StatusConflict, "方案标识 Key 已存在，请更换", "duplicate_key")
		return
	}
	id := newGUID()
	row := ProxyProfileRow{
		ID: id, Key: key, Name: strings.TrimSpace(payload.Name),
		Description: payload.Description, IsEnabled: payload.IsEnabled, SortOrder: payload.SortOrder,
	}
	endpoint, pu, pp, hasCreds, applyErr, ok := p.secrets.TryApplyForSave(r.Context(), id, row,
		&payload.ProxyURL, payload.CredentialAction, payload.Username, payload.Password)
	if !ok {
		fail(w, http.StatusBadRequest, applyErr, "invalid_proxy_url")
		return
	}
	row.ProxyURL = endpoint
	row.ProtectedUsername = optStr(pu, hasCreds || pu != "")
	row.ProtectedPassword = optStr(pp, hasCreds || pp != "")
	row.ConfigurationError = nil
	row.CreatedAt = time.Now().Format(time.RFC3339Nano)
	if _, err := p.store.Writer.ExecContext(r.Context(),
		"INSERT INTO ProxyProfiles (Id, [Key], Name, ProxyUrl, Revision, ProtectedUsername, ProtectedPassword, ConfigurationError, Description, IsEnabled, SortOrder, CreatedAt) VALUES (?,?,?,?,1,?,?,NULL,?,?,?,?)",
		row.ID, row.Key, row.Name, row.ProxyURL, row.ProtectedUsername, row.ProtectedPassword,
		row.Description, row.IsEnabled, row.SortOrder, row.CreatedAt); err != nil {
		fail(w, http.StatusInternalServerError, "写入代理方案失败", "storage_error")
		return
	}
	saved, _ := p.loadProfileRow(r.Context(), id)
	if saved != nil {
		row = *saved
	}
	okMsg(w, profileToResponse(row), "代理方案已创建")
}

func (p *Plugin) updateProfile(w http.ResponseWriter, r *http.Request) {
	if !p.developerFeaturesEnabled(r.Context()) || !p.proxyProfilesEnabled(r.Context()) {
		http.NotFound(w, r)
		return
	}
	var payload struct {
		Key              string  `json:"key"`
		Name             string  `json:"name"`
		ProxyURL         string  `json:"proxyUrl"`
		Description      *string `json:"description"`
		IsEnabled        bool    `json:"isEnabled"`
		SortOrder        int     `json:"sortOrder"`
		Revision         *int64  `json:"revision"`
		CredentialAction *string `json:"credentialAction"`
		Username         *string `json:"username"`
		Password         *string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		fail(w, http.StatusBadRequest, "请求体解析失败", "invalid_input")
		return
	}
	if strings.TrimSpace(payload.Name) == "" || strings.TrimSpace(payload.ProxyURL) == "" {
		fail(w, http.StatusBadRequest, "方案名称和代理地址不能为空", "invalid_input")
		return
	}
	row, err := p.loadProfileRow(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		fail(w, http.StatusInternalServerError, "读取代理方案失败", "storage_error")
		return
	}
	if row == nil {
		fail(w, http.StatusNotFound, "代理方案不存在", "proxy_not_found")
		return
	}
	oldRevision := row.Revision
	if payload.Revision != nil && *payload.Revision != oldRevision {
		fail(w, http.StatusConflict, "代理方案已修改，请刷新后重试", "proxy_revision_conflict")
		return
	}
	if strings.TrimSpace(payload.Key) != "" && !strings.EqualFold(strings.TrimSpace(payload.Key), row.Key) {
		var dup int
		_ = p.store.Reader.QueryRowContext(r.Context(), "SELECT COUNT(1) FROM ProxyProfiles WHERE [Key]=? AND Id<>? COLLATE NOCASE",
			strings.TrimSpace(payload.Key), row.ID).Scan(&dup)
		if dup > 0 {
			fail(w, http.StatusConflict, "方案标识 Key 已存在", "duplicate_key")
			return
		}
		row.Key = strings.TrimSpace(payload.Key)
	}
	endpoint, pu, pp, hasCreds, applyErr, ok := p.secrets.TryApplyForSave(r.Context(), row.ID, *row,
		&payload.ProxyURL, payload.CredentialAction, payload.Username, payload.Password)
	if !ok {
		fail(w, http.StatusBadRequest, applyErr, "invalid_proxy_url")
		return
	}
	row.ProxyURL = endpoint
	row.ProtectedUsername = optStr(pu, hasCreds || pu != "")
	row.ProtectedPassword = optStr(pp, hasCreds || pp != "")
	row.ConfigurationError = nil
	row.Name = strings.TrimSpace(payload.Name)
	row.Description = payload.Description
	row.IsEnabled = payload.IsEnabled
	row.SortOrder = payload.SortOrder
	row.UpdatedAt = strPtr(strVal(time.Now().UTC().Format(time.RFC3339Nano)))
	newRevision := oldRevision
	if newRevision < 1 {
		newRevision = 1
	}
	newRevision++
	row.Revision = newRevision
	res, err := p.store.Writer.ExecContext(r.Context(),
		"UPDATE ProxyProfiles SET [Key]=?, Name=?, ProxyUrl=?, Revision=?, ProtectedUsername=?, ProtectedPassword=?, ConfigurationError=?, Description=?, IsEnabled=?, SortOrder=?, UpdatedAt=? WHERE Id=? COLLATE NOCASE AND Revision=?",
		row.Key, row.Name, row.ProxyURL, row.Revision, row.ProtectedUsername, row.ProtectedPassword,
		row.ConfigurationError, row.Description, row.IsEnabled, row.SortOrder, row.UpdatedAt,
		row.ID, oldRevision)
	if err != nil {
		fail(w, http.StatusInternalServerError, "更新代理方案失败", "storage_error")
		return
	}
	if affected, aerr := res.RowsAffected(); aerr == nil && affected == 0 {
		fail(w, http.StatusConflict, "代理方案已修改，请刷新后重试", "proxy_revision_conflict")
		return
	}
	okMsg(w, profileToResponse(*row), "代理方案已更新")
}

func (p *Plugin) deleteProfile(w http.ResponseWriter, r *http.Request) {
	if !p.developerFeaturesEnabled(r.Context()) || !p.proxyProfilesEnabled(r.Context()) {
		http.NotFound(w, r)
		return
	}
	id := chi.URLParam(r, "id")
	conn, err := p.store.Writer.Conn(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "删除代理方案失败", "storage_error")
		return
	}
	defer conn.Close()
	if _, err := conn.ExecContext(r.Context(), "BEGIN IMMEDIATE"); err != nil {
		fail(w, http.StatusInternalServerError, "删除代理方案失败", "storage_error")
		return
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(r.Context()), "ROLLBACK")
		}
	}()
	// 先抢 SQLite 写锁再读引用：与策略写入同锁，杜绝 assign-vs-delete TOCTOU。
	var found int
	if err := conn.QueryRowContext(r.Context(), "SELECT COUNT(1) FROM ProxyProfiles WHERE Id=? COLLATE NOCASE", id).Scan(&found); err != nil || found == 0 {
		fail(w, http.StatusNotFound, "代理方案不存在", "proxy_not_found")
		return
	}
	var refs int
	if err := conn.QueryRowContext(r.Context(), "SELECT COUNT(1) FROM AccountNetworkPolicies WHERE ProxyProfileId=? COLLATE NOCASE", id).Scan(&refs); err != nil {
		fail(w, http.StatusInternalServerError, "删除代理方案失败", "storage_error")
		return
	}
	if refs > 0 {
		ownerRows, qerr := conn.QueryContext(r.Context(),
			"SELECT ProviderKey, AccountId FROM AccountNetworkPolicies WHERE ProxyProfileId=? COLLATE NOCASE", id)
		refsPayload := []map[string]any{}
		if qerr == nil {
			for ownerRows.Next() {
				var pk, aid string
				if ownerRows.Scan(&pk, &aid) == nil {
					refsPayload = append(refsPayload, map[string]any{"providerKey": pk, "accountId": strings.ToLower(aid)})
				}
			}
			ownerRows.Close()
		}
		writeJSON(w, http.StatusConflict, map[string]any{
			"success": false, "message": "代理方案仍被账户网络策略引用",
			"errorCode": "proxy_profile_in_use", "data": map[string]any{"references": refsPayload},
		})
		return
	}
	if _, err := conn.ExecContext(r.Context(), "DELETE FROM ProxyProfiles WHERE Id=? COLLATE NOCASE", id); err != nil {
		fail(w, http.StatusInternalServerError, "删除代理方案失败", "storage_error")
		return
	}
	if _, err := conn.ExecContext(r.Context(), "COMMIT"); err != nil {
		fail(w, http.StatusInternalServerError, "删除代理方案失败", "storage_error")
		return
	}
	committed = true
	okMsg(w, nil, "代理方案已删除")
}

func (p *Plugin) testProfile(w http.ResponseWriter, r *http.Request) {
	if !p.developerFeaturesEnabled(r.Context()) || !p.proxyProfilesEnabled(r.Context()) {
		http.NotFound(w, r)
		return
	}
	var payload struct {
		ProfileID *string `json:"profileId"`
		ProxyURL  string  `json:"proxyUrl"`
		TargetURL string  `json:"targetUrl"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		fail(w, http.StatusBadRequest, "请求体解析失败", "invalid_input")
		return
	}
	if (payload.ProfileID == nil || *payload.ProfileID == "") && strings.TrimSpace(payload.ProxyURL) == "" {
		fail(w, http.StatusBadRequest, "代理地址或方案 Id 不能为空", "invalid_proxy_url")
		return
	}
	proxyURL := strings.TrimSpace(payload.ProxyURL)
	var credentials *ProxyCredentials
	if payload.ProfileID != nil || !strings.Contains(proxyURL, "://") {
		row := (*ProxyProfileRow)(nil)
		if payload.ProfileID != nil {
			row, _ = p.loadProfileRow(r.Context(), *payload.ProfileID)
		} else {
			row = p.loadProfileRowByKey(r.Context(), proxyURL)
		}
		if row == nil {
			fail(w, http.StatusBadRequest, "代理方案不存在", "proxy_not_found")
			return
		}
		if row.ConfigurationError != nil && *row.ConfigurationError != "" {
			fail(w, http.StatusBadRequest, "代理方案配置需要修复", "invalid_legacy_proxy_endpoint")
			return
		}
		if !row.IsEnabled {
			fail(w, http.StatusBadRequest, "代理方案已停用", "proxy_disabled")
			return
		}
		sanitized, embedded, normErr := TryNormalizeProxyURL(row.ProxyURL)
		if normErr != "" || embedded != nil {
			fail(w, http.StatusBadRequest, "代理方案端点不可用", "invalid_proxy_url")
			return
		}
		proxyURL = sanitized
		creds, cerr := p.secrets.readCredentials(r.Context(), *row)
		if cerr != nil {
			fail(w, http.StatusBadRequest, "代理凭据不可用", "proxy_credentials_unavailable")
			return
		}
		credentials = creds
	} else {
		sanitized, creds, normErr := TryNormalizeProxyURL(proxyURL)
		if normErr != "" {
			fail(w, http.StatusBadRequest, normErr, "invalid_proxy_url")
			return
		}
		proxyURL = sanitized
		credentials = creds
	}

	targetURL := strings.TrimSpace(payload.TargetURL)
	if targetURL == "" {
		targetURL = "https://cp.cloudflare.com/generate_204"
	}
	if err := validateTestTarget(targetURL); err != nil {
		fail(w, http.StatusBadRequest, err.Error(), "invalid_target_url")
		return
	}

	start := time.Now()
	probe := &http.Client{
		Transport: p.buildProbeTransport(proxyURL, credentials),
		Timeout:   8 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, targetURL, nil)
	resp, err := probe.Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		// 传输异常文本可能含凭据/URL——绝不回显。
		okMsg(w, map[string]any{
			"isSuccess": false, "httpResponseReceived": false, "statusCode": 0,
			"latencyMs": latency, "errorMessage": "代理连接失败或超时", "targetUrl": targetURL,
		}, "代理连接失败或超时")
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	isSuccess := resp.StatusCode >= 200 && resp.StatusCode < 300
	message := "代理或测试目标返回非成功状态"
	if isSuccess {
		message = "连接成功"
	}
	data := map[string]any{
		"isSuccess": isSuccess, "httpResponseReceived": true, "statusCode": resp.StatusCode,
		"latencyMs": latency, "targetUrl": targetURL,
		"errorMessage": func() any {
			if isSuccess {
				return nil
			}
			return "代理或测试目标返回非成功状态"
		}(),
	}
	okMsg(w, data, func() string {
		if isSuccess {
			return "连接成功，延迟 " + itoa64(latency) + " ms"
		}
		return message
	}())
}

func (p *Plugin) loadProfileRowByKey(ctx context.Context, key string) *ProxyProfileRow {
	rows, err := p.store.Reader.QueryContext(ctx,
		"SELECT Id, [Key], Name, ProxyUrl, Revision, ProtectedUsername, ProtectedPassword, ConfigurationError, ProtectedLegacyConfiguration, Description, IsEnabled, SortOrder, CreatedAt, UpdatedAt FROM ProxyProfiles")
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var row ProxyProfileRow
		if err := rows.Scan(&row.ID, &row.Key, &row.Name, &row.ProxyURL, &row.Revision,
			&row.ProtectedUsername, &row.ProtectedPassword, &row.ConfigurationError,
			&row.ProtectedLegacyConfiguration, &row.Description, &row.IsEnabled, &row.SortOrder,
			&row.CreatedAt, &row.UpdatedAt); err != nil {
			return nil
		}
		if strings.EqualFold(row.Key, key) {
			return &row
		}
	}
	return nil
}

// buildProbeTransport 探测专用传输（Fail-Closed：非法地址直接报错不回退直连；凭据隔离绑定至本次探测传输）。
func (p *Plugin) buildProbeTransport(endpoint string, credentials *ProxyCredentials) http.RoundTripper {
	u, err := urlParseAbsolute(endpoint)
	if err != nil {
		return probeErrorRoundTripper{err: policyErr("invalid_proxy_url", "代理地址格式无效")}
	}
	proxyURL := *u
	proxyURL.User = nil
	transport := &http.Transport{TLSHandshakeTimeout: 10 * time.Second}
	switch strings.ToLower(proxyURL.Scheme) {
	case "socks4", "socks4a":
		transport.DialContext = newSocks4Dialer(proxyURL.Host, strings.EqualFold(proxyURL.Scheme, "socks4a"),
			func() string {
				if credentials != nil {
					return credentials.UserName
				}
				return ""
			}()).DialContext
	case "socks5", "http", "https":
		if credentials != nil {
			proxyURL.User = url.UserPassword(credentials.UserName, credentials.Password)
		}
		transport.Proxy = http.ProxyURL(&proxyURL)
	default:
		return probeErrorRoundTripper{err: policyErr("invalid_proxy_url", "不支持的代理协议")}
	}
	return transport
}

type probeErrorRoundTripper struct{ err error }

func (e probeErrorRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, e.err
}

func validateTestTarget(target string) error {
	u, err := url.Parse(target)
	if err != nil || !u.IsAbs() {
		return errors.New("测试目标必须是不含凭据的 HTTP 或 HTTPS 地址")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("测试目标必须是不含凭据的 HTTP 或 HTTPS 地址")
	}
	if u.User != nil || u.Hostname() == "" {
		return errors.New("测试目标必须是不含凭据的 HTTP 或 HTTPS 地址")
	}
	return nil
}

// ---- 帮手 ----

func optStr(v string, keep bool) *string {
	if !keep && v == "" {
		return nil
	}
	return strPtr(v)
}

func strVal(s string) string { return s }

func strPtr(s string) *string { return &s }

func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var digits []byte
	for v > 0 {
		digits = append([]byte{byte('0' + v%10)}, digits...)
		v /= 10
	}
	if neg {
		return "-" + string(digits)
	}
	return string(digits)
}

var _ pluginsdk.Plugin = (*Plugin)(nil)

// log slog.Logger 兼容（Runtime.Logger 注入）。
type slogLogger = slog.Logger

// ---- 通用响应帮手（对齐 admin-core 模式）----

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func okData(w http.ResponseWriter, data any) {
	writeJSON(w, http.StatusOK, domain.OK[any](data))
}

func okMsg(w http.ResponseWriter, data any, message string) {
	writeJSON(w, http.StatusOK, domain.OK[any](data, message))
}

func fail(w http.ResponseWriter, status int, message, code string) {
	// .NET 的失败响应是非泛型 ApiResponse.Fail(...)：没有 data 键。
	writeJSON(w, status, domain.Failure(message, code))
}
