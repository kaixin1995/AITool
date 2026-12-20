package domain

// Site 上游站点（Sites 表）。ManagedSource 非空 = OAuth 托管隐藏站点。
type Site struct {
	Id                string  `db:"Id"                json:"id"`
	Name              string  `db:"Name"              json:"name"`
	BaseUrl           string  `db:"BaseUrl"           json:"baseUrl"`
	EndpointPathMode  string  `db:"EndpointPathMode"  json:"endpointPathMode"` // standard-root / versioned-base
	ApiKey            string  `db:"ApiKey"            dbsecret:"1" json:"apiKey"`           // 保留兼容字段；自建站点实际密钥在 SiteKeys
	ProtocolType      string  `db:"ProtocolType"      json:"protocolType"`     // OpenAI / Anthropic / Responses / Gemini
	SupportsOpenAi    bool    `db:"SupportsOpenAi"    json:"supportsOpenAi"`
	SupportsAnthropic bool    `db:"SupportsAnthropic" json:"supportsAnthropic"`
	SupportsResponses bool    `db:"SupportsResponses" json:"supportsResponses"`
	IsEnabled         bool    `db:"IsEnabled"         json:"isEnabled"`
	CreatedAt         DbTime  `db:"CreatedAt"         json:"createdAt"`
	ManagedSource     *string `db:"ManagedSource"     json:"managedSource"` // null=自建；Codex/Google/Kimi/xai/device_oauth
	ExtraHeadersJson  *string `db:"ExtraHeadersJson"  dbsecret:"1" json:"extraHeadersJson"`
	ClientEmulation   string  `db:"ClientEmulation"   json:"clientEmulation"`
	EgressProxyUrl    *string `db:"EgressProxyUrl"    dbsecret:"1" json:"egressProxyUrl"`
	QuotaBalanceJson  *string `db:"QuotaBalanceJson"  json:"quotaBalanceJson"`
}

// 表名。
func (Site) TableName() string { return "Sites" }

// SiteKey 站点多密钥（SiteKeys 表）；Priority 越小越优先。
type SiteKey struct {
	Id                 string  `db:"Id"                  json:"id"`
	SiteId             string  `db:"SiteId"              json:"siteId"`
	KeyValue           string  `db:"KeyValue"            dbsecret:"1" json:"keyValue"`
	Remark             *string `db:"Remark"              json:"remark"`
	Priority           int     `db:"Priority"            json:"priority"`
	IsEnabled          bool    `db:"IsEnabled"           json:"isEnabled"`
	CreatedAt          DbTime  `db:"CreatedAt"           json:"createdAt"`
	LastQuotaRawJson   *string `db:"LastQuotaRawJson"    json:"lastQuotaRawJson"`
	LastQuotaCheckedAt *DbTime `db:"LastQuotaCheckedAt"  json:"lastQuotaCheckedAt"`
	LastQuotaStatus    *string `db:"LastQuotaStatus"     json:"lastQuotaStatus"`
	EgressProxyUrl     *string `db:"EgressProxyUrl"      dbsecret:"1" json:"egressProxyUrl"`
	LastQuotaError     *string `db:"LastQuotaError"      json:"lastQuotaError"`
}

func (SiteKey) TableName() string { return "SiteKeys" }
