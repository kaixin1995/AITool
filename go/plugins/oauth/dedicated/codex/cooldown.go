package codex

// Codex 额度被动冷却/恢复 + 重置额度
//（对齐 .NET CodexQuotaCooldownService / CodexCooldownRecoveryService / CodexResetCreditsService）。
// 错误判定移植自 CPA codex_executor.go：仅 usage_limit_reached 计入冷却；
// 普通 rate_limit_exceeded 是瞬时限流，不计入。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
)

// DefaultCooldown 无明确恢复时间时的默认冷却时长。
const DefaultCooldown = 30 * time.Minute

// localPersistTimeout 本地落盘段独立预算（与调用方取消隔离）。
const localPersistTimeout = 30 * time.Second

// CooldownRecoveryInterval 冷却恢复扫描周期（宿主调度）。
const CooldownRecoveryInterval = 2 * time.Minute

// ParseUsageLimitError 判定是否为 Codex usage limit 错误（对齐 IsUsageLimitError）。
// 仅匹配 error.type == "usage_limit_reached"（忽略大小写）；429/402 之外不算。
// coolingUntil：resets_at（unix 秒）优先，其次 now+resets_in_seconds，都没有则 now+30min。
func ParseUsageLimitError(httpStatus int, body string, now time.Time) (coolingUntil *time.Time, ok bool) {
	if httpStatus != http.StatusTooManyRequests && httpStatus != http.StatusPaymentRequired {
		return nil, false
	}
	if strings.TrimSpace(body) == "" {
		return nil, false
	}
	root, err := decodeRoot(body)
	if err != nil || root == nil {
		return nil, false
	}
	errObj, isObj := root["error"].(map[string]any)
	if !isObj {
		return nil, false
	}
	typ, isStr := errObj["type"].(string)
	if !isStr || !strings.EqualFold(typ, "usage_limit_reached") {
		return nil, false
	}
	switch v := errObj["resets_at"].(type) {
	case json.Number:
		if unix, err := v.Int64(); err == nil {
			t := time.Unix(unix, 0).UTC()
			return &t, true
		}
	}
	if secs, isNum := errObj["resets_in_seconds"].(json.Number); isNum {
		if n, err := secs.Int64(); err == nil {
			t := now.Add(time.Duration(n) * time.Second)
			return &t, true
		}
	}
	t := now.Add(DefaultCooldown)
	return &t, true
}

// QuotaResetResult 重置结果（对齐 CodexQuotaResetResult(Completed, CoolingCleared, UnconfirmedStep)）。
type QuotaResetResult struct {
	Completed bool
	// CoolingCleared 冷却标记是否已确认清除（落盘超时后读库确认的结果）。
	CoolingCleared  bool
	UnconfirmedStep string
}

// CooldownService 额度被动冷却与重置。
type CooldownService struct {
	Writer  *sql.DB
	Reader  dbQuerier
	OAuth   *OAuthClient
	Network netpolicy.BoundClientFactory
	Logger  *slog.Logger
	Now     func() time.Time
	// LocalPersistTimeout 本地落盘预算（0 = 立即超时，用于测试未确认路径）。
	LocalPersistTimeout *time.Duration
	Invalidate          func()
}

func (s *CooldownService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *CooldownService) persistTimeout() time.Duration {
	if s.LocalPersistTimeout != nil {
		return *s.LocalPersistTimeout
	}
	return localPersistTimeout
}

func (s *CooldownService) invalidate() {
	if s.Invalidate != nil {
		s.Invalidate()
	}
}

// TryApplyCooldownFromError 上游错误命中 usage limit → 标记冷却并禁用站点。返回是否命中。
// 列限定写回：防整行写回滚后台刷新刚写入的 token 等列。
func (s *CooldownService) TryApplyCooldownFromError(ctx context.Context, httpStatus int, responseBody, linkedSiteID string) (bool, error) {
	coolingUntil, ok := ParseUsageLimitError(httpStatus, responseBody, s.now())
	if !ok || coolingUntil == nil {
		return false, nil
	}
	var accountID string
	err := s.Reader.QueryRowContext(ctx, "SELECT Id FROM CodexAccounts WHERE LinkedSiteId=? COLLATE NOCASE LIMIT 1", linkedSiteID).Scan(&accountID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := s.ApplyCooldown(ctx, accountID, linkedSiteID, *coolingUntil); err != nil {
		return false, err
	}
	return true, nil
}

// ApplyCooldown 标记账号冷却到 until 并停用关联站点（缓存失效）；供被动冷却与统一插件能力接口共用。
func (s *CooldownService) ApplyCooldown(ctx context.Context, accountID, linkedSiteID string, until time.Time) error {
	if _, err := s.Writer.ExecContext(ctx,
		"UPDATE CodexAccounts SET IsQuotaCooling=1, QuotaCoolingUntil=? WHERE Id=? COLLATE NOCASE", domain.FormatDbTime(until), accountID); err != nil {
		return err
	}
	if _, err := s.Writer.ExecContext(ctx, "UPDATE Sites SET IsEnabled=0 WHERE Id=? COLLATE NOCASE AND IsEnabled=1", linkedSiteID); err != nil {
		return err
	}
	s.invalidate()
	if s.Logger != nil {
		s.Logger.Warn("Codex account cooling", "accountId", accountID, "until", until)
	}
	return nil
}

// Reset 手动重置额度冷却：① 在凭证锁内刷新令牌（空白 access_token 只拒绝依赖它的列，
// 已轮换的 refresh_token/id_token 仍独立落盘）；② 清除冷却标记（不改变启用状态）并
// 恢复仍启用的账号的站点路由，与手动禁用/到期恢复共用 SQLite 写锁。
// 本地落盘超时不重抛：改为读库确认已落盘的步骤（Unconfirmed*）。
func (s *CooldownService) Reset(ctx context.Context, accountID string) (QuotaResetResult, error) {
	account, err := loadCodexAccount(ctx, s.Reader, accountID)
	if err != nil {
		return QuotaResetResult{}, err
	}
	if account == nil {
		return QuotaResetResult{}, accountNotFoundError{accountID}
	}
	// 段 A：上游刷新（HTTP，随调用方取消），在账号凭证锁内。
	if account.RefreshToken != nil && strings.TrimSpace(*account.RefreshToken) != "" {
		release, err := credentialLocks.Acquire(ctx, "codex:"+strings.ToLower(accountID))
		if err != nil {
			return QuotaResetResult{}, err
		}
		var tokens *TokenSet
		var missing error
		func() {
			defer release()
			current, lerr := loadCodexAccount(ctx, s.Reader, accountID)
			if lerr != nil || current == nil {
				return
			}
			if current.RefreshToken == nil || strings.TrimSpace(*current.RefreshToken) == "" {
				missing = rejectedError{"账号没有 refresh_token"}
				return
			}
			account = current
			oauth := s.OAuth
			if s.Network != nil {
				rt := s.Network.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: VendorKey, AccountID: accountID}, "token-refresh")
				oauth = oauth.WithTransport(rt)
			}
			tokens, _ = oauth.RefreshToken(ctx, *current.RefreshToken) // 失败只告警，继续清冷却
		}()
		if missing != nil {
			return QuotaResetResult{}, missing
		}
		// 段 B：落盘（独立 30s 超时，与调用方取消隔离）。
		if tokens != nil && (tokens.AccessToken != "" || tokens.RefreshToken != "" || tokens.IDToken != "") {
			persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), localPersistTimeout)
			defer cancel()
			updated := *account
			hasAccessToken := tokens.AccessToken != ""
			if hasAccessToken {
				applyTokens(&updated, &TokenSet{AccessToken: tokens.AccessToken, ExpiresIn: tokens.ExpiresIn}, s.now())
			}
			if tokens.RefreshToken != "" {
				updated.RefreshToken = strPtr(tokens.RefreshToken)
			}
			if tokens.IDToken != "" {
				updated.IdToken = strPtr(tokens.IDToken)
			}
			if _, err := SaveCredentials(persistCtx, s.Writer, accountID, &updated, false, s.Logger); err != nil {
				s.invalidate()
				// .NET：落盘超时与失败都是 InvalidOperationException（管理端点 404），内层异常仅进日志。
				msg := "刷新后的凭证落盘失败，请检查账号并重新授权。"
				if errors.Is(err, context.DeadlineExceeded) {
					msg = "刷新后的凭证落盘超时，凭证可能丢失，请检查账号并重新授权。"
				}
				if s.Logger != nil {
					s.Logger.Warn("Quota reset credential persistence failed", "accountId", accountID, "error", err)
				}
				return QuotaResetResult{}, rejectedError{msg}
			}
			if !hasAccessToken && s.Logger != nil {
				s.Logger.Warn("Quota reset persisted partial credentials without an access token", "accountId", accountID)
			}
		}
	}

	result := QuotaResetResult{Completed: true, CoolingCleared: true}
	step := "清除冷却标记"
	persistTimeout := s.persistTimeout()
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
	defer cancel()
	err = s.clearCoolingAndRestoreSite(persistCtx, accountID, &step)
	if err != nil {
		if persistCtx.Err() != nil {
			// 不重抛超时；重新读库确认已经落盘的步骤。
			if s.Logger != nil {
				s.Logger.Warn("Quota reset persistence timeout", "accountId", accountID, "step", step)
			}
			result = s.readLocalResetState(ctx, accountID, step)
		} else {
			return QuotaResetResult{}, err
		}
	}
	s.invalidate()
	if s.Logger != nil {
		if result.Completed {
			s.Logger.Info("Codex account quota reset", "accountId", accountID)
		} else {
			s.Logger.Warn("Codex account quota reset incomplete", "accountId", accountID, "step", result.UnconfirmedStep)
		}
	}
	return result, nil
}

// clearCoolingAndRestoreSite 写锁内：清冷却标记 → 若账号仍启用则恢复站点路由。
func (s *CooldownService) clearCoolingAndRestoreSite(ctx context.Context, accountID string, step *string) error {
	conn, err := s.Writer.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	// 重置只清除冷却，不改变账号的启用状态。
	if _, err := conn.ExecContext(ctx, "UPDATE CodexAccounts SET IsQuotaCooling=0, QuotaCoolingUntil=NULL WHERE Id=? COLLATE NOCASE", accountID); err != nil {
		return err
	}
	*step = "恢复站点路由"
	var enabled int
	var linkedSiteID string
	if err := conn.QueryRowContext(ctx, "SELECT IsEnabled, LinkedSiteId FROM CodexAccounts WHERE Id=? COLLATE NOCASE", accountID).Scan(&enabled, &linkedSiteID); err != nil {
		return err
	}
	if enabled == 1 {
		if _, err := conn.ExecContext(ctx, "UPDATE Sites SET IsEnabled=1 WHERE Id=? COLLATE NOCASE AND IsEnabled=0", linkedSiteID); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

// readLocalResetState 读库确认重置已落盘到哪一步（对齐 TryReadLocalResetStateAsync）。
func (s *CooldownService) readLocalResetState(ctx context.Context, accountID, failedStep string) QuotaResetResult {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var cooling, enabled int
	var linkedSiteID string
	err := s.Reader.QueryRowContext(readCtx, "SELECT IsQuotaCooling, IsEnabled, LinkedSiteId FROM CodexAccounts WHERE Id=? COLLATE NOCASE", accountID).
		Scan(&cooling, &enabled, &linkedSiteID)
	if errors.Is(err, sql.ErrNoRows) {
		return QuotaResetResult{UnconfirmedStep: failedStep}
	}
	if err != nil {
		return QuotaResetResult{UnconfirmedStep: failedStep}
	}
	if cooling == 1 {
		return QuotaResetResult{UnconfirmedStep: "清除冷却标记"}
	}
	if enabled == 0 {
		return QuotaResetResult{Completed: true, CoolingCleared: true}
	}
	var siteEnabled int
	if err := s.Reader.QueryRowContext(readCtx, "SELECT IsEnabled FROM Sites WHERE Id=? COLLATE NOCASE", linkedSiteID).Scan(&siteEnabled); err != nil || siteEnabled != 1 {
		return QuotaResetResult{CoolingCleared: true, UnconfirmedStep: "恢复站点路由"}
	}
	return QuotaResetResult{Completed: true, CoolingCleared: true}
}

// RecoverDueCooling 冷却到期恢复（宿主按 CooldownRecoveryInterval 调度）。
// 尊重 OAuth 总开关；每账号独立写优先事务（与手动禁用串行化，不用事务前的旧快照恢复站点）。
func RecoverDueCooling(ctx context.Context, writer *sql.DB, reader dbQuerier, now time.Time, invalidate func()) (int, error) {
	var featuresEnabled int
	err := reader.QueryRowContext(ctx, "SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1").Scan(&featuresEnabled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if featuresEnabled != 1 {
		return 0, nil
	}
	rows, err := reader.QueryContext(ctx, "SELECT Id, QuotaCoolingUntil FROM CodexAccounts WHERE IsQuotaCooling=1 AND QuotaCoolingUntil IS NOT NULL")
	if err != nil {
		return 0, err
	}
	var due []string
	for rows.Next() {
		var id string
		var until sql.NullString
		if err := rows.Scan(&id, &until); err != nil {
			rows.Close()
			return 0, err
		}
		t, perr := domain.ParseDbStoredText(until.String)
		if perr == nil && !t.Time.After(now) {
			due = append(due, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	recovered := 0
	for _, id := range due {
		conn, err := writer.Conn(ctx)
		if err != nil {
			return recovered, err
		}
		n, err := recoverOneCooling(ctx, conn, id)
		_ = conn.Close()
		if err != nil {
			return recovered, err
		}
		if n {
			recovered++
		}
	}
	if recovered > 0 && invalidate != nil {
		invalidate()
	}
	return recovered, nil
}

func recoverOneCooling(ctx context.Context, conn *sql.Conn, accountID string) (bool, error) {
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return false, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	res, err := conn.ExecContext(ctx, `UPDATE CodexAccounts SET IsQuotaCooling=0, QuotaCoolingUntil=NULL
		WHERE Id=? COLLATE NOCASE AND IsQuotaCooling=1 AND QuotaCoolingUntil IS NOT NULL
		  AND (SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1)=1`, accountID)
	if err != nil {
		return false, err
	}
	changed, _ := res.RowsAffected()
	if changed == 0 {
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			return false, err
		}
		committed = true
		return false, nil
	}
	var enabled, manual, feature, reauth int
	var linkedSiteID string
	if err := conn.QueryRowContext(ctx,
		"SELECT IsEnabled, ManuallyDisabled, DisabledByFeatureToggle, RequiresReauth, LinkedSiteId FROM CodexAccounts WHERE Id=? COLLATE NOCASE", accountID).
		Scan(&enabled, &manual, &feature, &reauth, &linkedSiteID); err != nil {
		return false, err
	}
	if enabled == 1 && manual == 0 && feature == 0 && reauth == 0 {
		if _, err := conn.ExecContext(ctx, "UPDATE Sites SET IsEnabled=1 WHERE Id=? COLLATE NOCASE", linkedSiteID); err != nil {
			return false, err
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return false, err
	}
	committed = true
	return true, nil
}

// ---- 重置额度（wham/rate-limit-reset-credits）----

var (
	resetCreditsQueryEndpoint   = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits"
	resetCreditsConsumeEndpoint = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume"
)

// resetCreditsUserAgent 对齐 .NET 固定 UA（该端点沿用 CLI 形态）。
const resetCreditsUserAgent = "codex_cli_rs/0.76.0 (Debian 13.0.0; x86_64) WindowsTerminal"

// ResetCredit 单条重置额度。
type ResetCredit struct {
	ID        string
	Status    string
	GrantedAt *time.Time
	ExpiresAt *time.Time
}

// ResetCreditsInfo 重置额度查询结果。
type ResetCreditsInfo struct {
	Success        bool
	Error          string
	RawJSON        string
	AvailableCount int
	Credits        []ResetCredit
}

// ResetCreditsService 重置额度查询与消费。
type ResetCreditsService struct {
	HTTP    *http.Client
	Network netpolicy.BoundClientFactory
	Logger  *slog.Logger
	// QueryEndpoint / ConsumeEndpoint（空 = 生产端点；测试可替换）。
	QueryEndpoint   string
	ConsumeEndpoint string
}

func (s *ResetCreditsService) clientFor(account *domain.CodexAccount, purpose string) *http.Client {
	timeout := 30 * time.Second
	if s.HTTP != nil && s.HTTP.Timeout > 0 {
		timeout = s.HTTP.Timeout
	}
	if s.Network != nil && account != nil && strings.TrimSpace(account.Id) != "" {
		return &http.Client{
			Transport: s.Network.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: VendorKey, AccountID: account.Id}, purpose),
			Timeout:   timeout,
		}
	}
	if s.HTTP != nil {
		return s.HTTP
	}
	return http.DefaultClient
}

func (s *ResetCreditsService) newRequest(ctx context.Context, method, endpoint, token string, account *domain.CodexAccount, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", resetCreditsUserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("OpenAI-Beta", "codex-1")
	req.Header.Set("Originator", "Codex Desktop")
	if account.AccountId != nil && *account.AccountId != "" {
		req.Header.Set("Chatgpt-Account-Id", *account.AccountId)
	}
	return req, nil
}

// Query 查询可用重置额度（仅保留 available 且 reset_type=codex_rate_limits 且有 expires_at 的）。
func (s *ResetCreditsService) Query(ctx context.Context, account *domain.CodexAccount) *ResetCreditsInfo {
	info := &ResetCreditsInfo{}
	if account.AccessToken == nil || *account.AccessToken == "" {
		info.Error = "账号缺少 access token"
		return info
	}
	endpoint := s.QueryEndpoint
	if endpoint == "" {
		endpoint = resetCreditsQueryEndpoint
	}
	req, err := s.newRequest(ctx, http.MethodGet, endpoint, *account.AccessToken, account, nil)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	resp, err := s.clientFor(account, "reset-credits-query").Do(req)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	info.RawJSON = string(raw)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		info.Error = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, string(raw))
		return info
	}
	root, err := decodeRoot(info.RawJSON)
	if err != nil || root == nil {
		info.Error = "响应非 JSON 对象"
		return info
	}
	info.AvailableCount = parseResetTimestampCount(root["available_count"])
	if credits, ok := root["credits"].([]any); ok {
		for _, item := range credits {
			credit, isObj := item.(map[string]any)
			if !isObj {
				continue
			}
			if deref(optionalString(credit, "status")) != "available" || deref(optionalString(credit, "reset_type")) != "codex_rate_limits" {
				continue
			}
			expiresAt := parseResetTimestamp(credit["expires_at"])
			if expiresAt == nil {
				continue
			}
			id := deref(optionalString(credit, "id"))
			if id == "" {
				id = newGUIDN()
			}
			info.Credits = append(info.Credits, ResetCredit{
				ID: id, Status: "available", GrantedAt: parseResetTimestamp(credit["granted_at"]), ExpiresAt: expiresAt,
			})
		}
	}
	info.Success = true
	return info
}

// Consume 消费一条重置额度。
func (s *ResetCreditsService) Consume(ctx context.Context, account *domain.CodexAccount, redeemRequestID string) (bool, string) {
	if account.AccessToken == nil || *account.AccessToken == "" {
		return false, "账号缺少 access token"
	}
	endpoint := s.ConsumeEndpoint
	if endpoint == "" {
		endpoint = resetCreditsConsumeEndpoint
	}
	payload, _ := json.Marshal(map[string]string{"redeem_request_id": redeemRequestID})
	req, err := s.newRequest(ctx, http.MethodPost, endpoint, *account.AccessToken, account, strings.NewReader(string(payload)))
	if err != nil {
		return false, err.Error()
	}
	resp, err := s.clientFor(account, "reset-credits-consume").Do(req)
	if err != nil {
		return false, err.Error()
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, string(raw))
	}
	return true, ""
}

// parseResetTimestamp 对齐 .NET ParseTimestamp：unix 数字 / 数字字符串 / ISO 字符串。
func parseResetTimestamp(v any) *time.Time {
	switch t := v.(type) {
	case json.Number:
		if ts, err := t.Int64(); err == nil {
			u := time.Unix(ts, 0).UTC()
			return &u
		}
	case string:
		var ts int64
		if _, err := fmt.Sscanf(strings.TrimSpace(t), "%d", &ts); err == nil && fmt.Sprintf("%d", ts) == strings.TrimSpace(t) {
			u := time.Unix(ts, 0).UTC()
			return &u
		}
		if u, err := parseDateTimeOffset(t); err == nil {
			return &u
		}
	}
	return nil
}

// parseResetTimestampCount available_count：数字或数字字符串，否则 0。
func parseResetTimestampCount(v any) int {
	if n, ok := v.(json.Number); ok {
		if i, err := n.Int64(); err == nil {
			return int(i)
		}
	}
	if s, ok := v.(string); ok {
		var i int
		if _, err := fmt.Sscanf(strings.TrimSpace(s), "%d", &i); err == nil {
			return i
		}
	}
	return 0
}
