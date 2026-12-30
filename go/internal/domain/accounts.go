package domain

import "github.com/kaixin1995/AITool/go/internal/decimal"

// CodexAccount OpenAI Codex OAuth 账号（AccountId+Email 组成 workspace 复合判重键）。
type CodexAccount struct {
	Id                      string   `db:"Id"                    json:"id"`
	DisplayName             string   `db:"DisplayName"           json:"displayName"`
	IsDisplayNameCustom     bool     `db:"IsDisplayNameCustom"   json:"isDisplayNameCustom"`
	Email                   *string  `db:"Email"                 json:"email"`
	AccountId               *string  `db:"AccountId"             json:"accountId"` // chatgpt_account_id，标识 workspace
	PlanType                *string  `db:"PlanType"              json:"planType"`  // free/plus/team/pro
	AccessToken             *string  `db:"AccessToken"           dbsecret:"1" json:"accessToken"`
	RefreshToken            *string  `db:"RefreshToken"          dbsecret:"1" json:"refreshToken"`
	IdToken                 *string  `db:"IdToken"               dbsecret:"1" json:"idToken"`
	TokenExpiresAt          *DbTime  `db:"TokenExpiresAt"        json:"tokenExpiresAt"`
	LastRefreshAt           *DbTime  `db:"LastRefreshAt"         json:"lastRefreshAt"`
	LinkedSiteId            string   `db:"LinkedSiteId"          json:"linkedSiteId"`
	IsEnabled               bool     `db:"IsEnabled"             json:"isEnabled"`
	RequiresReauth          bool     `db:"RequiresReauth"        json:"requiresReauth"`
	DisabledByFeatureToggle bool     `db:"DisabledByFeatureToggle" json:"disabledByFeatureToggle"`
	ManuallyDisabled        bool     `db:"ManuallyDisabled"      json:"manuallyDisabled"`
	AutoDisableThreshold    *float64 `db:"AutoDisableThreshold" json:"autoDisableThreshold"`
	IsQuotaCooling          bool     `db:"IsQuotaCooling"        json:"isQuotaCooling"`
	QuotaCoolingUntil       *DbTime  `db:"QuotaCoolingUntil"     json:"quotaCoolingUntil"`
	LastQuotaRawJson        *string  `db:"LastQuotaRawJson"      json:"lastQuotaRawJson"`
	LastQuotaCheckedAt      *DbTime  `db:"LastQuotaCheckedAt"    json:"lastQuotaCheckedAt"`
	CreatedAt               DbTime   `db:"CreatedAt"             json:"createdAt"`
}

func (CodexAccount) TableName() string { return "CodexAccounts" }

// CodexQuotaPeriod Codex 额度周期历史曲线快照。
type CodexQuotaPeriod struct {
	Id                string           `db:"Id"               json:"id"`
	AccountId         string           `db:"AccountId"        json:"accountId"`
	SiteId            string           `db:"SiteId"           json:"siteId"`
	WindowId          string           `db:"WindowId"         json:"windowId"`
	Label             string           `db:"Label"            json:"label"`
	DurationSeconds   float64          `db:"DurationSeconds"  json:"durationSeconds"`
	StartAt           DbTime           `db:"StartAt"          json:"startAt"`
	ResetAt           DbTime           `db:"ResetAt"          json:"resetAt"`
	EndAt             *DbTime          `db:"EndAt"            json:"endAt"`
	BoundaryUncertain bool             `db:"BoundaryUncertain" json:"boundaryUncertain"`
	FirstObservedAt   DbTime           `db:"FirstObservedAt"  json:"firstObservedAt"`
	LastObservedAt    DbTime           `db:"LastObservedAt"   json:"lastObservedAt"`
	UsedPercent       *float64         `db:"UsedPercent"      json:"usedPercent"`
	InputTokens       int64            `db:"InputTokens"      json:"inputTokens"`
	CachedTokens      int64            `db:"CachedTokens"     json:"cachedTokens"`
	OutputTokens      int64            `db:"OutputTokens"     json:"outputTokens"`
	RequestCount      int              `db:"RequestCount"     json:"requestCount"`
	SuccessCount      *int             `db:"SuccessCount"     json:"successCount"`
	LastUsageAt       *DbTime          `db:"LastUsageAt"      json:"lastUsageAt"`
	UnknownCount      int              `db:"UnknownCount"     json:"unknownCount"`
	EstimatedCostUsd  *decimal.Decimal `db:"EstimatedCostUsd" json:"estimatedCostUsd"`
	UnpricedCount     *int             `db:"UnpricedCount"    json:"unpricedCount"`
	ModelsJson        *string          `db:"ModelsJson"       json:"modelsJson"`
	AggregatedAt      DbTime           `db:"AggregatedAt"     json:"aggregatedAt"`
}

func (CodexQuotaPeriod) TableName() string { return "CodexQuotaPeriods" }

// GoogleAccount Antigravity / Gemini 账号。
type GoogleAccount struct {
	Id                      string  `db:"Id"                      json:"id"`
	DisplayName             string  `db:"DisplayName"             json:"displayName"`
	Email                   *string `db:"Email"                   json:"email"`
	AccountKind             string  `db:"AccountKind"             json:"accountKind"`
	ProjectId               *string `db:"ProjectId"               json:"projectId"`
	SubscriptionTier        *string `db:"SubscriptionTier"        json:"subscriptionTier"`
	CreditAmount            *int    `db:"CreditAmount"            json:"creditAmount"`
	AccessToken             *string `db:"AccessToken"             dbsecret:"1" json:"accessToken"`
	RefreshToken            *string `db:"RefreshToken"            dbsecret:"1" json:"refreshToken"`
	TokenExpiresAt          *DbTime `db:"TokenExpiresAt"          json:"tokenExpiresAt"`
	LastRefreshAt           *DbTime `db:"LastRefreshAt"           json:"lastRefreshAt"`
	LinkedSiteId            string  `db:"LinkedSiteId"            json:"linkedSiteId"`
	IsEnabled               bool    `db:"IsEnabled"               json:"isEnabled"`
	RequiresReauth          bool    `db:"RequiresReauth"          json:"requiresReauth"`
	DisabledByFeatureToggle bool    `db:"DisabledByFeatureToggle" json:"disabledByFeatureToggle"`
	ManuallyDisabled        bool    `db:"ManuallyDisabled"        json:"manuallyDisabled"`
	DisabledByUpstream      bool    `db:"DisabledByUpstream"      json:"disabledByUpstream"`
	IsQuotaCooling          bool    `db:"IsQuotaCooling"          json:"isQuotaCooling"`
	QuotaCoolingUntil       *DbTime `db:"QuotaCoolingUntil"       json:"quotaCoolingUntil"`
	LastQuotaRawJson        *string `db:"LastQuotaRawJson"        json:"lastQuotaRawJson"`
	LastQuotaCheckedAt      *DbTime `db:"LastQuotaCheckedAt"      json:"lastQuotaCheckedAt"`
	DeviceProfileJson       *string `db:"DeviceProfileJson"       json:"deviceProfileJson,omitempty"`
	CreatedAt               DbTime  `db:"CreatedAt"               json:"createdAt"`
}

func (GoogleAccount) TableName() string { return "GoogleAccounts" }

// GoogleQuotaPeriod Google / Antigravity 额度周期历史快照（5H / 周配额）。
type GoogleQuotaPeriod struct {
	Id                string           `db:"Id"                json:"id"`
	AccountId         string           `db:"AccountId"         json:"accountId"`
	SiteId            string           `db:"SiteId"            json:"siteId"`
	WindowId          string           `db:"WindowId"          json:"windowId"`
	Label             string           `db:"Label"             json:"label"`
	DurationSeconds   float64          `db:"DurationSeconds"   json:"durationSeconds"`
	StartAt           DbTime           `db:"StartAt"           json:"startAt"`
	ResetAt           DbTime           `db:"ResetAt"           json:"resetAt"`
	EndAt             *DbTime          `db:"EndAt"             json:"endAt"`
	BoundaryUncertain bool             `db:"BoundaryUncertain" json:"boundaryUncertain"`
	FirstObservedAt   DbTime           `db:"FirstObservedAt"   json:"firstObservedAt"`
	LastObservedAt    DbTime           `db:"LastObservedAt"    json:"lastObservedAt"`
	UsedPercent       *float64         `db:"UsedPercent"       json:"usedPercent"`
	InputTokens       int64            `db:"InputTokens"       json:"inputTokens"`
	CachedTokens      int64            `db:"CachedTokens"      json:"cachedTokens"`
	OutputTokens      int64            `db:"OutputTokens"      json:"outputTokens"`
	RequestCount      int              `db:"RequestCount"      json:"requestCount"`
	SuccessCount      *int             `db:"SuccessCount"      json:"successCount"`
	LastUsageAt       *DbTime          `db:"LastUsageAt"       json:"lastUsageAt"`
	UnknownCount      int              `db:"UnknownCount"      json:"unknownCount"`
	EstimatedCostUsd  *decimal.Decimal `db:"EstimatedCostUsd"  json:"estimatedCostUsd"`
	UnpricedCount     *int             `db:"UnpricedCount"     json:"unpricedCount"`
	ModelsJson        *string          `db:"ModelsJson"        json:"modelsJson"`
	AggregatedAt      DbTime           `db:"AggregatedAt"      json:"aggregatedAt"`
}

func (GoogleQuotaPeriod) TableName() string { return "GoogleQuotaPeriods" }

// KimiAccount Kimi CLI 账号。
type KimiAccount struct {
	Id                      string  `db:"Id"                      json:"id"`
	DisplayName             string  `db:"DisplayName"             json:"displayName"`
	Email                   *string `db:"Email"                   json:"email"`
	UserId                  *string `db:"UserId"                  json:"userId"`
	DeviceId                *string `db:"DeviceId"                json:"deviceId"`
	AccessToken             *string `db:"AccessToken"             dbsecret:"1" json:"accessToken"`
	RefreshToken            *string `db:"RefreshToken"            dbsecret:"1" json:"refreshToken"`
	TokenType               *string `db:"TokenType"               json:"tokenType"`
	Scope                   *string `db:"Scope"                   json:"scope"`
	TokenExpiresAt          *DbTime `db:"TokenExpiresAt"          json:"tokenExpiresAt"`
	LastRefreshAt           *DbTime `db:"LastRefreshAt"           json:"lastRefreshAt"`
	LinkedSiteId            string  `db:"LinkedSiteId"            json:"linkedSiteId"`
	IsEnabled               bool    `db:"IsEnabled"               json:"isEnabled"`
	RequiresReauth          bool    `db:"RequiresReauth"          json:"requiresReauth"`
	ManuallyDisabled        bool    `db:"ManuallyDisabled"        json:"manuallyDisabled"`
	DisabledByFeatureToggle bool    `db:"DisabledByFeatureToggle" json:"disabledByFeatureToggle"`
	LastQuotaRawJson        *string `db:"LastQuotaRawJson"        json:"lastQuotaRawJson"`
	LastQuotaCheckedAt      *DbTime `db:"LastQuotaCheckedAt"      json:"lastQuotaCheckedAt"`
	IsDeleted               bool    `db:"IsDeleted"               json:"isDeleted"`
	CreatedAt               DbTime  `db:"CreatedAt"               json:"createdAt"`
	UpdatedAt               DbTime  `db:"UpdatedAt"               json:"updatedAt"`
}

func (KimiAccount) TableName() string { return "KimiAccounts" }

// XaiAccount xAI / Grok 账号。
type XaiAccount struct {
	Id                      string  `db:"Id"                      json:"id"`
	DisplayName             string  `db:"DisplayName"             json:"displayName"`
	Email                   *string `db:"Email"                   json:"email"`
	ExternalUserId          *string `db:"ExternalUserId"          json:"externalUserId"`
	AccessToken             *string `db:"AccessToken"             dbsecret:"1" json:"accessToken"`
	RefreshToken            *string `db:"RefreshToken"            dbsecret:"1" json:"refreshToken"`
	Scope                   *string `db:"Scope"                   json:"scope"`
	TokenExpiresAt          *DbTime `db:"TokenExpiresAt"          json:"tokenExpiresAt"`
	LastRefreshAt           *DbTime `db:"LastRefreshAt"           json:"lastRefreshAt"`
	RequiresReauth          bool    `db:"RequiresReauth"          json:"requiresReauth"`
	LinkedSiteId            string  `db:"LinkedSiteId"            json:"linkedSiteId"`
	IsEnabled               bool    `db:"IsEnabled"               json:"isEnabled"`
	ManuallyDisabled        bool    `db:"ManuallyDisabled"        json:"manuallyDisabled"`
	DisabledByFeatureToggle bool    `db:"DisabledByFeatureToggle" json:"disabledByFeatureToggle"`
	LastQuotaRawJson        *string `db:"LastQuotaRawJson"        json:"lastQuotaRawJson"`
	LastQuotaCheckedAt      *DbTime `db:"LastQuotaCheckedAt"      json:"lastQuotaCheckedAt"`
	IsDeleted               bool    `db:"IsDeleted"               json:"isDeleted"`
	CreatedAt               DbTime  `db:"CreatedAt"               json:"createdAt"`
	UpdatedAt               DbTime  `db:"UpdatedAt"               json:"updatedAt"`
}

func (XaiAccount) TableName() string { return "XaiAccounts" }

// DeviceOAuthAccount 通用多厂商设备码账号（VendorKey 区分 12 厂商）。
type DeviceOAuthAccount struct {
	Id                      string  `db:"Id"                      json:"id"`
	VendorKey               string  `db:"VendorKey"               json:"vendorKey"`
	DisplayName             string  `db:"DisplayName"             json:"displayName"`
	IsDisplayNameCustom     bool    `db:"IsDisplayNameCustom"     json:"isDisplayNameCustom"`
	Email                   *string `db:"Email"                   json:"email"`
	ExternalUserId          *string `db:"ExternalUserId"          json:"externalUserId"`
	AccessToken             *string `db:"AccessToken"             dbsecret:"1" json:"accessToken"`
	RefreshToken            *string `db:"RefreshToken"            dbsecret:"1" json:"refreshToken"`
	TokenExpiresAt          *DbTime `db:"TokenExpiresAt"          json:"tokenExpiresAt"`
	LastRefreshAt           *DbTime `db:"LastRefreshAt"           json:"lastRefreshAt"`
	RequiresReauth          bool    `db:"RequiresReauth"          json:"requiresReauth"`
	ExtraJson               *string `db:"ExtraJson"               dbsecret:"1" json:"extraJson"`
	LinkedSiteId            string  `db:"LinkedSiteId"            json:"linkedSiteId"`
	IsEnabled               bool    `db:"IsEnabled"               json:"isEnabled"`
	ManuallyDisabled        bool    `db:"ManuallyDisabled"        json:"manuallyDisabled"`
	DisabledByFeatureToggle bool    `db:"DisabledByFeatureToggle" json:"disabledByFeatureToggle"`
	LastQuotaRawJson        *string `db:"LastQuotaRawJson"        json:"lastQuotaRawJson"`
	LastQuotaCheckedAt      *DbTime `db:"LastQuotaCheckedAt"      json:"lastQuotaCheckedAt"`
	IsDeleted               bool    `db:"IsDeleted"               json:"isDeleted"`
	CreatedAt               DbTime  `db:"CreatedAt"               json:"createdAt"`
	UpdatedAt               DbTime  `db:"UpdatedAt"               json:"updatedAt"`
}

func (DeviceOAuthAccount) TableName() string { return "DeviceOAuthAccounts" }
