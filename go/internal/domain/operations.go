package domain

import "strings"

// SystemRuntimeSettings 全局运行参数（单例行 Id=1）。
// 字段名保持 .NET Codex* 旧列名（DB 列即 Codex*，JSON/属性语义已泛化为 OAuth——
// SQLite 历史列名不可改，红线：不许改已有列名）。
type SystemRuntimeSettings struct {
	Id                                  int     `db:"Id"                              json:"id"`
	ProxyRequestTimeoutSeconds          int     `db:"ProxyRequestTimeoutSeconds"      json:"proxyRequestTimeoutSeconds"`
	ProxyStreamIdleTimeoutSeconds       int     `db:"ProxyStreamIdleTimeoutSeconds"   json:"proxyStreamIdleTimeoutSeconds"`
	ProxyRetryCount                     int     `db:"ProxyRetryCount"                 json:"proxyRetryCount"`
	RateLimitRetryCount                 int     `db:"RateLimitRetryCount"             json:"rateLimitRetryCount"`
	DetectionRequestTimeoutSeconds      int     `db:"DetectionRequestTimeoutSeconds"  json:"detectionRequestTimeoutSeconds"`
	DetectionRetryCount                 int     `db:"DetectionRetryCount"             json:"detectionRetryCount"`
	DetectionConcurrency                int     `db:"DetectionConcurrency"            json:"detectionConcurrency"`
	CircuitBreakerFailureThreshold      int     `db:"CircuitBreakerFailureThreshold"  json:"circuitBreakerFailureThreshold"`
	CircuitBreakerRecoveryMinutes       int     `db:"CircuitBreakerRecoveryMinutes"   json:"circuitBreakerRecoveryMinutes"`
	UsageLogRetentionDays               int     `db:"UsageLogRetentionDays"           json:"usageLogRetentionDays"`
	UsageLogAutoCleanupEnabled          bool    `db:"UsageLogAutoCleanupEnabled"      json:"usageLogAutoCleanupEnabled"`
	DeveloperFeaturesEnabled            bool    `db:"DeveloperFeaturesEnabled"        json:"developerFeaturesEnabled"`
	DeveloperTraceEnabled               bool    `db:"DeveloperTraceEnabled"           json:"developerTraceEnabled"`
	DeveloperFailureDumpEnabled         bool    `db:"DeveloperFailureDumpEnabled"     json:"developerFailureDumpEnabled"`
	DeveloperSimulatorEnabled           bool    `db:"DeveloperSimulatorEnabled"       json:"developerSimulatorEnabled"`
	DeveloperProtocolDiagnosticsEnabled bool    `db:"DeveloperProtocolDiagnosticsEnabled" json:"developerProtocolDiagnosticsEnabled"`
	DeveloperSqlMigrationsEnabled       bool    `db:"DeveloperSqlMigrationsEnabled"   json:"developerSqlMigrationsEnabled"`
	DeveloperProxyProfilesEnabled       bool    `db:"DeveloperProxyProfilesEnabled"   json:"developerProxyProfilesEnabled"`
	ConcurrencyMode                     int     `db:"ConcurrencyMode"                 json:"concurrencyMode"` // 0=SkipOnFull 1=WaitForSlot
	ConcurrencyQueueTimeoutSeconds      int     `db:"ConcurrencyQueueTimeoutSeconds"  json:"concurrencyQueueTimeoutSeconds"`
	RouteQuotaOrderingEnabled           bool    `db:"RouteQuotaOrderingEnabled"       json:"routeQuotaOrderingEnabled"`
	SessionAffinityEnabled              bool    `db:"SessionAffinityEnabled"          json:"sessionAffinityEnabled"`
	TieredRouteCooldownEnabled          bool    `db:"TieredRouteCooldownEnabled"      json:"tieredRouteCooldownEnabled"`
	StrictClientErrorFallbackEnabled    bool    `db:"StrictClientErrorFallbackEnabled" json:"strictClientErrorFallbackEnabled"`
	StreamHeadBufferEnabled             bool    `db:"StreamHeadBufferEnabled"         json:"streamHeadBufferEnabled"`
	LastUsageLogPrunedAt                *DbTime `db:"LastUsageLogPrunedAt"           json:"lastUsageLogPrunedAt"`
	LastUsageLogPrunedCount             int     `db:"LastUsageLogPrunedCount"         json:"lastUsageLogPrunedCount"`
	CodexFeaturesEnabled                bool    `db:"CodexFeaturesEnabled"            json:"oauthFeaturesEnabled"` // JSON 名泛化为 oauth*
	CodexInspectionEnabled              bool    `db:"CodexInspectionEnabled"          json:"oauthInspectionEnabled"`
	CodexInspectionIntervalSeconds      int     `db:"CodexInspectionIntervalSeconds"  json:"oauthInspectionIntervalSeconds"`
	CodexQuotaMaxCacheHours             int     `db:"CodexQuotaMaxCacheHours"         json:"oauthQuotaMaxCacheHours"`
	CodexAutoDisableThresholdPercent    int     `db:"CodexAutoDisableThresholdPercent" json:"oauthAutoDisableThresholdPercent"`
	CodexInspectionCacheEnabled         bool    `db:"CodexInspectionCacheEnabled"     json:"oauthInspectionCacheEnabled"`
	ResponsesUnknownItemPolicy          *string `db:"ResponsesUnknownItemPolicy"      json:"responsesUnknownItemPolicy"`
	DefaultAiTargetMappingId            *string `db:"DefaultAiTargetMappingId"       json:"defaultAiTargetMappingId"`
	DefaultAiReasoningEffort            *string `db:"DefaultAiReasoningEffort"       json:"defaultAiReasoningEffort"`
	CodexWeeklyAnchorEnabled            bool    `db:"CodexWeeklyAnchorEnabled"       json:"codexWeeklyAnchorEnabled"`
}

// NormalizeAiReasoningEffort 校验并归一化 AI 助手思考等级白名单；空串/default 归一为 ""（跟随模型/上游默认）。
func NormalizeAiReasoningEffort(raw string) (string, bool) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "", "default":
		return "", true
	case "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra":
		return v, true
	default:
		return "", false
	}
}

// EffectiveDefaultAiReasoningEffort 返回有效的默认 AI 助手思考等级（未配置或无法识别返回 ""）。
func (s *SystemRuntimeSettings) EffectiveDefaultAiReasoningEffort() string {
	if s == nil || s.DefaultAiReasoningEffort == nil {
		return ""
	}
	v, ok := NormalizeAiReasoningEffort(*s.DefaultAiReasoningEffort)
	if !ok {
		return ""
	}
	return v
}

// EffectiveResponsesUnknownItemPolicy 返回有效的 Responses 未知条目家族策略（缺省/无法识别按 "warn" 处理）。
func (s *SystemRuntimeSettings) EffectiveResponsesUnknownItemPolicy() string {
	if s != nil && s.ResponsesUnknownItemPolicy != nil && *s.ResponsesUnknownItemPolicy == "reject" {
		return "reject"
	}
	return "warn"
}

// NormalizeDefaults 填充可空兼容列的默认展示值（避免旧库 NULL 导致前端异常）。
func (s *SystemRuntimeSettings) NormalizeDefaults() {
	if s == nil {
		return
	}
	eff := "warn"
	if s.ResponsesUnknownItemPolicy != nil {
		v := *s.ResponsesUnknownItemPolicy
		if v == "reject" || v == "warn" {
			eff = v
		}
	}
	s.ResponsesUnknownItemPolicy = &eff
}

func (SystemRuntimeSettings) TableName() string { return "SystemRuntimeSettings" }

// QuotaRecheckSchedule 自动禁用账号的 40–60 分钟随机复查持久日程。
type QuotaRecheckSchedule struct {
	ProviderKey              string  `db:"ProviderKey"              json:"providerKey"`
	AccountId                string  `db:"AccountId"                json:"accountId"`
	Generation               string  `db:"Generation"               json:"generation"`
	NextCheckAtUtcTicks      int64   `db:"NextCheckAtUtcTicks"      json:"nextCheckAtUtcTicks"`
	CreatedAtUtcTicks        int64   `db:"CreatedAtUtcTicks"        json:"createdAtUtcTicks"`
	UpdatedAtUtcTicks        int64   `db:"UpdatedAtUtcTicks"        json:"updatedAtUtcTicks"`
	LastResetCheckAtUtcTicks *int64  `db:"LastResetCheckAtUtcTicks" json:"lastResetCheckAtUtcTicks"`
	LeaseToken               *string `db:"LeaseToken"               json:"leaseToken"`
	LeaseExpiresAtUtcTicks   *int64  `db:"LeaseExpiresAtUtcTicks"   json:"leaseExpiresAtUtcTicks"`
}

func (QuotaRecheckSchedule) TableName() string { return "QuotaRecheckSchedules" }

// AccountNetworkPolicy 账号三态出口网络（Mode: 0=Legacy 1=Direct 2=ProxyProfile）。
type AccountNetworkPolicy struct {
	ProviderKey       string  `db:"ProviderKey"       json:"providerKey"`
	AccountId         string  `db:"AccountId"         json:"accountId"`
	Mode              int     `db:"Mode"              json:"mode"`
	ProxyProfileId    *string `db:"ProxyProfileId"  json:"proxyProfileId"`
	Revision          string  `db:"Revision"          json:"revision"` // CAS 字符串（勿与 ProxyProfile.Revision int64 混用）
	CreatedAtUtcTicks int64   `db:"CreatedAtUtcTicks" json:"createdAtUtcTicks"`
	UpdatedAtUtcTicks int64   `db:"UpdatedAtUtcTicks" json:"updatedAtUtcTicks"`
}

func (AccountNetworkPolicy) TableName() string { return "AccountNetworkPolicies" }

// ProxyProfile 出站网络代理方案（凭据密文存 Protected*）。
type ProxyProfile struct {
	Id                           string  `db:"Id"                          json:"id"`
	Key                          string  `db:"Key"                         json:"key"` // 唯一稳定标识
	Name                         string  `db:"Name"                        json:"name"`
	ProxyUrl                     string  `db:"ProxyUrl"                    json:"proxyUrl"` // 公开形态不含凭据
	Revision                     int64   `db:"Revision"                    json:"revision"`
	ProtectedUsername            *string `db:"ProtectedUsername"           json:"-"` // 密文不出 API
	ProtectedPassword            *string `db:"ProtectedPassword"           json:"-"`
	ConfigurationError           *string `db:"ConfigurationError"          json:"configurationError"`
	ProtectedLegacyConfiguration *string `db:"ProtectedLegacyConfiguration" json:"-"`
	Description                  *string `db:"Description"                 json:"description"`
	IsEnabled                    bool    `db:"IsEnabled"                   json:"isEnabled"`
	SortOrder                    int     `db:"SortOrder"                   json:"sortOrder"`
	CreatedAt                    DbTime  `db:"CreatedAt"                   json:"createdAt"`
	UpdatedAt                    *DbTime `db:"UpdatedAt"                   json:"updatedAt"`
}

func (ProxyProfile) TableName() string { return "ProxyProfiles" }

// SessionIsolationKey 衍生会话隔离主密钥（v2=Raw 明文 Base64 随库保存；v1=DataProtection 密文）。
type SessionIsolationKey struct {
	Id           int    `db:"Id"           json:"id"`
	Version      int    `db:"Version"      json:"version"`
	ProtectedKey string `db:"ProtectedKey" json:"protectedKey"`
}

func (SessionIsolationKey) TableName() string { return "SessionIsolationKeys" }

// SessionIsolationKeyMetadata 密钥元数据（存储字符串 SHA-256 指纹）。
type SessionIsolationKeyMetadata struct {
	Id                      int    `db:"Id"                       json:"id"`
	Version                 int    `db:"Version"                  json:"version"`
	ProtectedKeyFingerprint string `db:"ProtectedKeyFingerprint" json:"protectedKeyFingerprint"`
}

func (SessionIsolationKeyMetadata) TableName() string { return "SessionIsolationKeyMetadata" }

// SqlMigrationExecution SQL 迁移审计（含试运行）。
type SqlMigrationExecution struct {
	Id             string  `db:"Id"             json:"id"`
	FileName       string  `db:"FileName"       json:"fileName"`
	FileHash       string  `db:"FileHash"       json:"fileHash"`
	DryRun         bool    `db:"DryRun"         json:"dryRun"`
	Success        bool    `db:"Success"        json:"success"`
	RowsAffected   int     `db:"RowsAffected"   json:"rowsAffected"`
	StatementCount int     `db:"StatementCount" json:"statementCount"`
	DurationMs     int     `db:"DurationMs"     json:"durationMs"`
	ErrorMessage   *string `db:"ErrorMessage"   json:"errorMessage"`
	OperatorIp     *string `db:"OperatorIp"     json:"operatorIp"`
	ExecutedAt     DbTime  `db:"ExecutedAt"     json:"executedAt"`
}

func (SqlMigrationExecution) TableName() string { return "SqlMigrationExecutions" }

// RefreshTokenRecord 管理端 JWT RefreshToken（Token=大写 hex HMAC-SHA256 存储）。
type RefreshTokenRecord struct {
	Token     string `db:"Token"     json:"token"`
	SubjectId string `db:"SubjectId" json:"subjectId"`
	ExpiresAt DbTime `db:"ExpiresAt" json:"expiresAt"`
	CreatedAt DbTime `db:"CreatedAt" json:"createdAt"`
}

func (RefreshTokenRecord) TableName() string { return "RefreshToken" }
