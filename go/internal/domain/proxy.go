package domain

import "github.com/kaixin1995/AITool/go/internal/decimal"

// ProxyRouteEntry 路由入口（对外模型名；可被号池托管）。
type ProxyRouteEntry struct {
	Id              string  `db:"Id"              json:"id"`
	EntryName       string  `db:"EntryName"       json:"entryName"`
	IsDisabled      bool    `db:"IsDisabled"      json:"isDisabled"`
	ManagedByPoolId *string `db:"ManagedByPoolId" json:"managedByPoolId"`
	CreatedAt       DbTime  `db:"CreatedAt"       json:"createdAt"`
}

func (ProxyRouteEntry) TableName() string { return "ProxyRouteEntries" }

// ProxyRouteRule 路由候选规则：TargetKind Site=直接站点 / RouteEntry=引用另一入口。
type ProxyRouteRule struct {
	Id                      string  `db:"Id"                     json:"id"`
	ExternalModelName       string  `db:"ExternalModelName"      json:"externalModelName"`
	UpstreamModelName       string  `db:"UpstreamModelName"      json:"upstreamModelName"`
	TargetKind              string  `db:"TargetKind"             json:"targetKind"`
	TargetRouteEntryId      *string `db:"TargetRouteEntryId"     json:"targetRouteEntryId"`
	TargetRouteEntryName    *string `db:"TargetRouteEntryName"   json:"targetRouteEntryName"`
	ManagedByPoolId         *string `db:"ManagedByPoolId"        json:"managedByPoolId"`
	ManagedPoolMemberSiteId *string `db:"ManagedPoolMemberSiteId" json:"managedPoolMemberSiteId"`
	SiteId                  string  `db:"SiteId"                 json:"siteId"`
	SiteModelName           string  `db:"SiteModelName"          json:"siteModelName"`
	Priority                int     `db:"Priority"               json:"priority"`
	ModelPriority           int     `db:"ModelPriority"          json:"modelPriority"`
	InstancePriority        int     `db:"InstancePriority"       json:"instancePriority"`
	IsEnabled               bool    `db:"IsEnabled"              json:"isEnabled"`
	AvailabilityMode        string  `db:"AvailabilityMode"       json:"availabilityMode"` // AllDay/AvailableOnly/Unavailable
	TimeRangesJson          string  `db:"TimeRangesJson"         json:"timeRangesJson"`
}

func (ProxyRouteRule) TableName() string { return "ProxyRouteRules" }

// ProxyAccessKey 代理接入密钥；AccessKeyHash = SHA256 hex（大写，.NET Convert.ToHexString）。
type ProxyAccessKey struct {
	Id                string `db:"Id"               json:"id"`
	KeyName           string `db:"KeyName"          json:"keyName"`
	PlainKey          string `db:"PlainKey"         dbsecret:"1" json:"plainKey"` // 静态加密保存（SIV-XChaCha20-Poly1305），供管理端按需查看/复制；旧版行可能为空
	AccessKeyHash     string `db:"AccessKeyHash"    json:"accessKeyHash"`
	MaskedValue       string `db:"MaskedValue"      json:"maskedValue"`
	IsEnabled         bool   `db:"IsEnabled"        json:"isEnabled"`
	AllowedRouteNames string `db:"AllowedRouteNames" json:"allowedRouteNames"` // JSON 数组；空=全部允许
}

func (ProxyAccessKey) TableName() string { return "ProxyAccessKeys" }

// ProxyUsageLog 尝试级用量日志（遥测契约红线：取消也落库；四元组口径）。
type ProxyUsageLog struct {
	Id                  string  `db:"Id"                  json:"id"`
	SessionDigest       *string `db:"SessionDigest"       json:"sessionDigest"`
	ParentSessionDigest *string `db:"ParentSessionDigest" json:"parentSessionDigest"`
	RequestId           string  `db:"RequestId"           json:"requestId"`
	AccessKeyId         string  `db:"AccessKeyId"         json:"accessKeyId"`
	ProtocolType        string  `db:"ProtocolType"        json:"protocolType"`
	ForwardingMode      *string `db:"ForwardingMode"      json:"forwardingMode"` // direct / bridge
	RequestModel        string  `db:"RequestModel"        json:"requestModel"`
	AttemptedModel      string  `db:"AttemptedModel"      json:"attemptedModel"`
	TargetSiteId        string  `db:"TargetSiteId"        json:"targetSiteId"`
	Status              string  `db:"Status"              json:"status"` // success / fail
	Source              string  `db:"Source"              json:"source"`
	RetryCount          int     `db:"RetryCount"          json:"retryCount"`
	RateLimitRetries    int     `db:"RateLimitRetries"    json:"rateLimitRetries"`
	AttemptIndex        int     `db:"AttemptIndex"        json:"attemptIndex"`
	IsFinalResult       bool    `db:"IsFinalResult"       json:"isFinalResult"`
	FallbackTriggered   bool    `db:"FallbackTriggered"   json:"fallbackTriggered"`
	ErrorMessage        string  `db:"ErrorMessage"        json:"errorMessage"`
	HttpStatusCode      *int    `db:"HttpStatusCode"      json:"httpStatusCode"`
	ErrorCategory       *string `db:"ErrorCategory"       json:"errorCategory"`
	InputTokens         int     `db:"InputTokens"         json:"inputTokens"` // 不含缓存的新输入
	CachedTokens        int     `db:"CachedTokens"        json:"cachedTokens"`
	OutputTokens        int     `db:"OutputTokens"        json:"outputTokens"`
	TotalTokens         int     `db:"TotalTokens"         json:"totalTokens"` // = Input+Cached+Output
	IsStreaming         bool    `db:"IsStreaming"         json:"isStreaming"`
	IsStreamInterrupted bool    `db:"IsStreamInterrupted" json:"isStreamInterrupted"`
	FirstTokenLatencyMs int     `db:"FirstTokenLatencyMs" json:"firstTokenLatencyMs"`
	StreamDurationMs    int     `db:"StreamDurationMs"    json:"streamDurationMs"`
	TotalDurationMs     int     `db:"TotalDurationMs"     json:"totalDurationMs"`
	ReasoningEffort     string  `db:"ReasoningEffort"     json:"reasoningEffort"`
	RequestedAt         DbTime  `db:"RequestedAt"         json:"requestedAt"`
}

func (ProxyUsageLog) TableName() string { return "ProxyUsageLogs" }

// CompatibilityProfile 字段级改写规则集（RulesJson 为 CompatibilityRule 数组）。
type CompatibilityProfile struct {
	Id          string `db:"Id"          json:"id"`
	Name        string `db:"Name"        json:"name"`
	Description string `db:"Description" json:"description"`
	RulesJson   string `db:"RulesJson"   json:"rulesJson"`
	IsEnabled   bool   `db:"IsEnabled"   json:"isEnabled"`
	CreatedAt   DbTime `db:"CreatedAt"   json:"createdAt"`
	UpdatedAt   DbTime `db:"UpdatedAt"   json:"updatedAt"`
}

func (CompatibilityProfile) TableName() string { return "CompatibilityProfiles" }

// CompatibilityRule 规则 DTO（存于 RulesJson；op: strip/rename/default/keep_reasoning/sanitize_schema/sanitize_prompt/virtualize_tools）。
type CompatibilityRule struct {
	Op     string `json:"op,omitempty"`
	Target string `json:"target,omitempty"`
	From   string `json:"from,omitempty"`
	To     string `json:"to,omitempty"`
	Key    string `json:"key,omitempty"`
	Value  string `json:"value,omitempty"`
	Scope  string `json:"scope,omitempty"` // passthrough / bridge / all
}

// UpstreamReferenceOwner Responses 有状态引用归属账本（24h TTL；先落库再暴露）。
type UpstreamReferenceOwner struct {
	ClientScope       string `db:"ClientScope"       json:"clientScope"`
	Kind              int    `db:"Kind"              json:"kind"`
	LookupDigest      string `db:"LookupDigest"      json:"lookupDigest"`
	OwnerProviderKey  string `db:"OwnerProviderKey"  json:"ownerProviderKey"`
	OwnerAccountId    string `db:"OwnerAccountId"    json:"ownerAccountId"`
	UpstreamNamespace string `db:"UpstreamNamespace" json:"upstreamNamespace"`
	IsNative          bool   `db:"IsNative"          json:"isNative"`
	ExposureStatus    int    `db:"ExposureStatus"    json:"exposureStatus"`
	CreatedAtUtcTicks int64  `db:"CreatedAtUtcTicks" json:"createdAtUtcTicks"`
	ExpiresAtUtcTicks int64  `db:"ExpiresAtUtcTicks" json:"expiresAtUtcTicks"`
	IsConflict        bool   `db:"IsConflict"        json:"isConflict"`
}

func (UpstreamReferenceOwner) TableName() string { return "UpstreamReferenceOwners" }

// AccountPool 生成式号池。
type AccountPool struct {
	Id                 string  `db:"Id"                 json:"id"`
	Name               string  `db:"Name"               json:"name"`
	VendorKey          string  `db:"VendorKey"          json:"vendorKey"`
	PlanType           *string `db:"PlanType"           json:"planType"`
	AutoIncludeMembers bool    `db:"AutoIncludeMembers" json:"autoIncludeMembers"`
	ExposedModelsJson  *string `db:"ExposedModelsJson"  json:"exposedModelsJson"` // 空=全部
	CreatedAt          DbTime  `db:"CreatedAt"          json:"createdAt"`
	UpdatedAt          DbTime  `db:"UpdatedAt"          json:"updatedAt"`
}

func (AccountPool) TableName() string { return "AccountPools" }

// AccountPoolMember 号池成员。
type AccountPoolMember struct {
	Id           string `db:"Id"           json:"id"`
	PoolId       string `db:"PoolId"       json:"poolId"`
	AccountRefId string `db:"AccountRefId" json:"accountRefId"`
	LinkedSiteId string `db:"LinkedSiteId" json:"linkedSiteId"`
	Priority     int    `db:"Priority"     json:"priority"`
	Excluded     bool   `db:"Excluded"     json:"excluded"`
	AddedAt      DbTime `db:"AddedAt"      json:"addedAt"`
}

func (AccountPoolMember) TableName() string { return "AccountPoolMembers" }

// GatewayRequestMetric 网关预算独立结算账本（ticks 存时间）。
type GatewayRequestMetric struct {
	Id                  string          `db:"Id"                 json:"id"`
	AccessKeyId         string          `db:"AccessKeyId"        json:"accessKeyId"`
	SessionDigest       string          `db:"SessionDigest"      json:"sessionDigest"`
	ParentSessionDigest string          `db:"ParentSessionDigest" json:"parentSessionDigest"`
	StartedUtcTicks     int64           `db:"StartedUtcTicks"    json:"startedUtcTicks"`
	RequestBytes        int64           `db:"RequestBytes"       json:"requestBytes"`
	ResponseBytes       int64           `db:"ResponseBytes"      json:"responseBytes"`
	DurationMs          int64           `db:"DurationMs"         json:"durationMs"`
	StatusCode          int             `db:"StatusCode"         json:"statusCode"`
	Tokens              int64           `db:"Tokens"             json:"tokens"`
	CostUsd             decimal.Decimal `db:"CostUsd"            json:"costUsd"`
	Unpriced            bool            `db:"Unpriced"           json:"unpriced"`
	Outcome             string          `db:"Outcome"            json:"outcome"`
}

func (GatewayRequestMetric) TableName() string { return "GatewayRequestMetrics" }
