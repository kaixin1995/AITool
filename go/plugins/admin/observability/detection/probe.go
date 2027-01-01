// Package detection 实现模型可用性检测、禁用站点探测、有界后台队列与秒级抖动巡检调度插件（G8.3）。
package detection

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/storage"
	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
)

const emptyGUID = "00000000-0000-0000-0000-000000000000"

// ProbeRequest 单次探测出站转发输入。
type ProbeRequest struct {
	Target                   *metadata.RouteTarget
	ClientProtocol           string
	ActualProtocol           string
	RawBody                  []byte
	TimeoutSeconds           int
	StreamIdleTimeoutSeconds int
	RetryCount               int
	SessionScope             string
	EgressPurpose            string
}

// ProbeResponse 单次探测出站结果。
type ProbeResponse struct {
	Success             bool
	StatusCode          int
	ErrorMessage        string
	RateLimitRetryCount int
	InputTokens         int64
	CachedTokens        int64
	OutputTokens        int64
	IsStreamInterrupted bool
	IsCanceled          bool
	FirstTokenMs        int64
	StreamDurationMs    int64
	TotalDurationMs     int64
}

// TargetForwarder 由宿主（internal/proxywiring）实现的解耦单目标转发端口。
type TargetForwarder interface {
	ForwardProbe(ctx context.Context, req ProbeRequest) ProbeResponse
}

// UsageRecorder 用量日志写入钩子（宿主接 *coreproxy.UsageLogWriter.Enqueue）。
type UsageRecorder func(entry *domain.ProxyUsageLog)

// ProbeResultItem 探测单项返回 DTO。
type ProbeResultItem struct {
	MappingID       string  `json:"mappingId"`
	SiteName        string  `json:"siteName"`
	RemoteModelName string  `json:"remoteModelName"`
	Status          string  `json:"status"`
	DurationMs      *int    `json:"durationMs"`
	Error           *string `json:"error,omitempty"`
}

// ProbeService 真实请求式映射探活服务。
type ProbeService struct {
	Writer    *sql.DB
	Reader    *sql.DB
	Forwarder TargetForwarder
	RecordLog UsageRecorder
	Now       func() time.Time
	Logger    *slog.Logger
}

func (s *ProbeService) nowUTC() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// ProbeOptions 单次探测的可选自定义执行参数（留空时沿用系统默认行为）。
type ProbeOptions struct {
	CustomPrompt    string
	MaxOutputTokens int
	// SkipDisabled 为 true 时（定时任务默认开启）：不看额度，只要站点、模型或映射处于禁用状态就跳过，未禁用则执行。
	SkipDisabled bool
}

// ProbeMapping 对指定 SiteModelMapping 发起一次真实请求并记录结果到 SiteModelMappings 与 ProxyUsageLogs。
func (s *ProbeService) ProbeMapping(ctx context.Context, mappingID, source string) ProbeResultItem {
	return s.ProbeMappingWithOptions(ctx, mappingID, source, ProbeOptions{})
}

// ProbeMappingWithOptions 按可选自定义参数（提示词/最大输出 Token/是否跳过已禁用目标）执行单次映射探测。
func (s *ProbeService) ProbeMappingWithOptions(ctx context.Context, mappingID, source string, opts ProbeOptions) ProbeResultItem {
	var mapping domain.SiteModelMapping
	found, err := storage.QueryFirst(ctx, s.Reader, &mapping, "LOWER(Id) = LOWER(?)", mappingID)
	if err != nil || !found {
		msg := "映射不存在"
		return ProbeResultItem{MappingID: mappingID, Status: "fail", Error: &msg}
	}
	var site domain.Site
	foundSite, _ := storage.QueryFirst(ctx, s.Reader, &site, "LOWER(Id) = LOWER(?)", mapping.SiteId)
	var model domain.ModelLibraryItem
	foundModel, _ := storage.QueryFirst(ctx, s.Reader, &model, "LOWER(Id) = LOWER(?)", mapping.ModelLibraryItemId)
	if !foundSite || !foundModel {
		msg := "站点或模型不存在"
		return ProbeResultItem{MappingID: mapping.Id, SiteName: site.Name, RemoteModelName: mapping.RemoteModelName, Status: "fail", Error: &msg}
	}
	if opts.SkipDisabled && (!site.IsEnabled || !mapping.IsEnabled || !model.IsEnabled) {
		reason := "已禁用"
		switch {
		case !site.IsEnabled:
			reason = "站点已禁用"
		case !mapping.IsEnabled:
			reason = "映射已禁用"
		case !model.IsEnabled:
			reason = "模型已禁用"
		}
		return ProbeResultItem{
			MappingID:       mapping.Id,
			SiteName:        site.Name,
			RemoteModelName: mapping.RemoteModelName,
			Status:          "skipped",
			Error:           &reason,
		}
	}

	var rt domain.SystemRuntimeSettings
	_, _ = storage.QueryFirst(ctx, s.Reader, &rt, "Id = 1")
	timeoutSec := rt.DetectionRequestTimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = 30
	}

	proto := metadata.ResolveSiteProtocolType(site.SupportsOpenAi, site.SupportsAnthropic, site.SupportsResponses, site.ProtocolType)
	cand, actualProto, credErr := s.buildCandidate(ctx, site, model, mapping, proto)
	var res ProbeResponse
	if credErr != "" {
		res = ProbeResponse{Success: false, StatusCode: 503, ErrorMessage: credErr}
	} else if s.Forwarder == nil {
		res = ProbeResponse{Success: false, StatusCode: 503, ErrorMessage: "检测转发器未装配"}
	} else {
		clientProto := clientProtocolForProbe(actualProto)
		prompt := strings.TrimSpace(opts.CustomPrompt)
		if prompt == "" {
			prompt = buildRandomMathPrompt()
		}
		body := buildProbeBodyWithTokens(actualProto, mapping.RemoteModelName, prompt, opts.MaxOutputTokens)
		res = s.Forwarder.ForwardProbe(ctx, ProbeRequest{
			Target:                   cand,
			ClientProtocol:           clientProto,
			ActualProtocol:           actualProto,
			RawBody:                  body,
			TimeoutSeconds:           timeoutSec,
			StreamIdleTimeoutSeconds: maxInt(rt.ProxyStreamIdleTimeoutSeconds, maxInt(timeoutSec, 120)),
			RetryCount:               rt.DetectionRetryCount,
			SessionScope:             "admin:health",
			EgressPurpose:            "health",
		})
		if res.IsCanceled {
			return ProbeResultItem{MappingID: mapping.Id, SiteName: site.Name, RemoteModelName: mapping.RemoteModelName, Status: "fail"}
		}
		if !res.Success {
			res.ErrorMessage = "检测请求失败"
		}
	}

	status := "fail"
	if res.Success {
		status = "success"
	}
	now := s.nowUTC()
	_, _ = s.Writer.ExecContext(ctx,
		`UPDATE SiteModelMappings SET LastStatus=?, LastCheckedAt=? WHERE Id=?`,
		status, domain.FormatDbTime(now), mapping.Id,
	)

	var httpCode *int
	if res.StatusCode > 0 {
		c := res.StatusCode
		httpCode = &c
	}
	errMsg := ""
	if !res.Success {
		errMsg = res.ErrorMessage
	}
	entry := &domain.ProxyUsageLog{
		Id:                  newGUID(),
		RequestId:           newGUID(),
		AccessKeyId:         emptyGUID,
		ProtocolType:        proto,
		RequestModel:        model.ModelName,
		AttemptedModel:      mapping.RemoteModelName,
		TargetSiteId:        site.Id,
		Status:              status,
		Source:              source,
		RateLimitRetries:    res.RateLimitRetryCount,
		AttemptIndex:        1,
		IsFinalResult:       true,
		FallbackTriggered:   false,
		ErrorMessage:        errMsg,
		HttpStatusCode:      httpCode,
		InputTokens:         int(res.InputTokens),
		CachedTokens:        int(res.CachedTokens),
		OutputTokens:        int(res.OutputTokens),
		TotalTokens:         int(res.InputTokens + res.CachedTokens + res.OutputTokens),
		IsStreaming:         false,
		IsStreamInterrupted: res.IsStreamInterrupted,
		FirstTokenLatencyMs: int(res.FirstTokenMs),
		StreamDurationMs:    int(res.StreamDurationMs),
		TotalDurationMs:     int(res.TotalDurationMs),
		RequestedAt:         domain.NewDbTime(now),
	}
	if s.RecordLog != nil {
		s.RecordLog(entry)
	} else {
		_ = storage.Insert(ctx, s.Writer, entry)
	}

	dur := int(res.TotalDurationMs)
	var errOut *string
	if !res.Success && errMsg != "" {
		errOut = &errMsg
	}
	return ProbeResultItem{
		MappingID:       mapping.Id,
		SiteName:        site.Name,
		RemoteModelName: mapping.RemoteModelName,
		Status:          status,
		DurationMs:      &dur,
		Error:           errOut,
	}
}

func (s *ProbeService) buildCandidate(ctx context.Context, site domain.Site, model domain.ModelLibraryItem, mapping domain.SiteModelMapping, proto string) (*metadata.RouteTarget, string, string) {
	var keys []domain.SiteKey
	_ = storage.QueryAll(ctx, s.Reader, &keys, "LOWER(SiteId) = LOWER(?) AND IsEnabled = 1 ORDER BY Priority ASC, CreatedAt ASC, Id ASC", site.Id)
	apiKey := site.ApiKey
	siteKeyID := ""
	egProxy := derefStr(site.EgressProxyUrl)
	if len(keys) > 0 {
		siteKeyID = keys[0].Id
		if strings.TrimSpace(keys[0].KeyValue) != "" {
			apiKey = keys[0].KeyValue
		}
		if keys[0].EgressProxyUrl != nil && strings.TrimSpace(*keys[0].EgressProxyUrl) != "" {
			egProxy = *keys[0].EgressProxyUrl
		}
	}
	if mapping.EgressProxyUrl != nil && strings.TrimSpace(*mapping.EgressProxyUrl) != "" {
		egProxy = *mapping.EgressProxyUrl
	}

	hdrJSON := metadata.MergeExtraHeaders(site.ExtraHeadersJson, &model, mapping)
	ms := derefStr(site.ManagedSource)
	emul := metadata.ResolveClientEmulation(mapping.ClientEmulation, model.ClientEmulation, site.ClientEmulation, ms)
	overrideEffort := strings.TrimSpace(derefStr(mapping.OverrideReasoningEffort))
	if overrideEffort == "" {
		overrideEffort = strings.TrimSpace(model.OverrideReasoningEffort)
	}
	compatRules := metadata.LoadCompatibilityRules(ctx, s.Reader, model.CompatibilityProfileId)

	var acctIdentity *netpolicy.AccountIdentity
	var projectID string
	if ms != "" {
		acctIdentity, projectID = lookupManagedIdentity(ctx, s.Reader, site.Id, ms)
		if acctIdentity == nil {
			// 安全兜底：托管站点缺失所属账号身份时拒绝降级为普通请求。
			return nil, proto, "检测因账号或网络安全处理失败"
		}
	}

	// 普通非 Google 托管且非 Antigravity 域名的 Gemini 兼容站按 OpenAI chat/completions 探活；
	// Google 托管站点（含反代自定义域名）或 Antigravity 域名走 v1internal Gemini 信封。
	actualProto := proto
	if strings.EqualFold(proto, metadata.ProtocolGemini) &&
		!(strings.EqualFold(ms, domain.ManagedSourceGoogle) || protocore.IsAntigravityTarget(site.BaseUrl)) {
		actualProto = metadata.ProtocolOpenAI
	}

	return &metadata.RouteTarget{
		SiteId:                  site.Id,
		SiteKeyId:               siteKeyID,
		ApiKey:                  apiKey,
		CircuitKey:              metadata.BuildCircuitKey(site.Id, siteKeyID, mapping.RemoteModelName),
		SiteName:                site.Name,
		ManagedSource:           ms,
		ProtocolType:            actualProto,
		SupportsOpenAi:          site.SupportsOpenAi,
		SupportsAnthropic:       site.SupportsAnthropic,
		SupportsResponses:       metadata.SupportsResponses(site.SupportsOpenAi, site.SupportsAnthropic, site.SupportsResponses, site.ProtocolType),
		EndpointPathMode:        site.EndpointPathMode,
		BaseUrl:                 site.BaseUrl,
		ExternalModelName:       model.ModelName,
		UpstreamModelName:       mapping.RemoteModelName,
		SiteModelName:           mapping.RemoteModelName,
		ExtraHeadersJson:        hdrJSON,
		ClientEmulation:         emul,
		EgressProxyUrl:          egProxy,
		OverrideReasoningEffort: overrideEffort,
		CompatibilityRulesJson:  compatRules,
		MaxConcurrency:          mapping.MaxConcurrency,
		GoogleProjectId:         projectID,
		AccountIdentity:         acctIdentity,
	}, actualProto, ""
}

func lookupManagedIdentity(ctx context.Context, r *sql.DB, siteID, managedSource string) (*netpolicy.AccountIdentity, string) {
	low := strings.ToLower(strings.TrimSpace(managedSource))
	type tableSpec struct {
		table      string
		provKey    string
		hasProj    bool
		softDelete bool
	}
	var spec tableSpec
	switch {
	case strings.Contains(low, "codex"):
		spec = tableSpec{"CodexAccounts", domain.ProviderCodex, false, false}
	case strings.Contains(low, "google"):
		spec = tableSpec{"GoogleAccounts", domain.ProviderGoogle, true, false}
	case strings.Contains(low, "kimi"):
		spec = tableSpec{"KimiAccounts", domain.ProviderKimi, false, true}
	case strings.Contains(low, "xai"):
		spec = tableSpec{"XaiAccounts", domain.ProviderXai, false, true}
	case strings.Contains(low, "device"):
		spec = tableSpec{"DeviceOAuthAccounts", domain.ProviderDeviceOAuth, false, true}
	default:
		return nil, ""
	}
	cols := "Id"
	if spec.hasProj {
		cols = "Id, ProjectId"
	}
	where := "LinkedSiteId = ? COLLATE NOCASE"
	if spec.softDelete {
		where += " AND IsDeleted = 0"
	}
	if spec.hasProj {
		var id string
		var proj sql.NullString
		if err := r.QueryRowContext(ctx, "SELECT "+cols+" FROM "+spec.table+" WHERE "+where+" LIMIT 1", siteID).Scan(&id, &proj); err == nil && id != "" {
			return &netpolicy.AccountIdentity{ProviderKey: spec.provKey, AccountID: id}, proj.String
		}
		return nil, ""
	}
	var id string
	if err := r.QueryRowContext(ctx, "SELECT "+cols+" FROM "+spec.table+" WHERE "+where+" LIMIT 1", siteID).Scan(&id); err == nil && id != "" {
		return &netpolicy.AccountIdentity{ProviderKey: spec.provKey, AccountID: id}, ""
	}
	return nil, ""
}

func clientProtocolForProbe(actualProto string) string {
	switch {
	case strings.EqualFold(actualProto, metadata.ProtocolResponses):
		return metadata.ProtocolResponses
	case strings.EqualFold(actualProto, metadata.ProtocolAnthropic):
		return metadata.ProtocolAnthropic
	default:
		return metadata.ProtocolOpenAI
	}
}

func buildProbeBody(proto, modelName, msg string) []byte {
	return buildProbeBodyWithTokens(proto, modelName, msg, 64)
}

func buildProbeBodyWithTokens(proto, modelName, msg string, maxTokens int) []byte {
	if maxTokens <= 0 {
		maxTokens = 64
	} else if maxTokens > 256 {
		maxTokens = 256
	}
	var payload any
	switch strings.ToLower(proto) {
	case "anthropic":
		payload = map[string]any{
			"model":      modelName,
			"messages":   []map[string]any{{"role": "user", "content": msg}},
			"max_tokens": maxTokens,
			"stream":     false,
		}
	case "responses":
		// OpenAI Responses API 要求 max_output_tokens >= 16。
		respMax := maxTokens
		if respMax < 16 {
			respMax = 16
		}
		payload = map[string]any{
			"model": modelName,
			"input": []map[string]any{
				{
					"type": "message",
					"role": "user",
					"content": []map[string]any{
						{"type": "input_text", "text": msg},
					},
				},
			},
			"max_output_tokens": respMax,
			"stream":            false,
			"store":             false,
		}
	default:
		payload = map[string]any{
			"model":      modelName,
			"messages":   []map[string]any{{"role": "user", "content": msg}},
			"max_tokens": maxTokens,
			"stream":     false,
		}
	}
	b, _ := json.Marshal(payload)
	return b
}

func buildRandomMathPrompt() string {
	switch cryptoIntN(5) {
	case 0:
		a, b := 1+cryptoIntN(99), 1+cryptoIntN(99)
		return fmt.Sprintf("请直接回答结果，不要解释：%d + %d = ?", a, b)
	case 1:
		s, step := 1+cryptoIntN(19), 2+cryptoIntN(7)
		return fmt.Sprintf("请直接回答数列的下一个数字，不要解释：%d, %d, %d, %d, ?", s, s+step, s+2*step, s+3*step)
	case 2:
		a, b := 1+cryptoIntN(990), 2+cryptoIntN(990)
		return fmt.Sprintf("只回答较大的那个数字，不要其他内容：%d 和 %d 哪个大？", a, b)
	case 3:
		const chars = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
		buf := make([]byte, 6)
		for i := range buf {
			buf[i] = chars[cryptoIntN(len(chars))]
		}
		return "请原样输出这串字符，不要加任何其他内容：" + string(buf)
	default:
		pool := []string{
			"水的沸点在标准大气压下是多少摄氏度？只回答数字。",
			"一年有多少个月？只回答数字。",
			"一周有几天？只回答数字。",
			"一天有多少个小时？只回答数字。",
		}
		return pool[cryptoIntN(len(pool))]
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func cryptoIntN(n int) int {
	if n <= 1 {
		return 0
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	return int(binary.LittleEndian.Uint32(b[:]) % uint32(n))
}

func newGUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
