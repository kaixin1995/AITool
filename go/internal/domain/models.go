package domain

// ModelLibraryItem 对外标准模型库。
type ModelLibraryItem struct {
	Id                      string  `db:"Id"                      json:"id"`
	ModelName               string  `db:"ModelName"               json:"modelName"` // 统一模型名=路由入口名（唯一）
	DisplayName             string  `db:"DisplayName"             json:"displayName"`
	ModelType               string  `db:"ModelType"               json:"modelType"`
	OverrideReasoningEffort string  `db:"OverrideReasoningEffort" json:"overrideReasoningEffort"`
	CompatibilityProfileId  *string `db:"CompatibilityProfileId"  json:"compatibilityProfileId"`
	ClientEmulation         string  `db:"ClientEmulation"         json:"clientEmulation"`
	ExtraHeadersJson        *string `db:"ExtraHeadersJson"        dbsecret:"1" json:"extraHeadersJson"`
	IsEnabled               bool    `db:"IsEnabled"               json:"isEnabled"`
	CreatedAt               DbTime  `db:"CreatedAt"               json:"createdAt"`
}

func (ModelLibraryItem) TableName() string { return "ModelLibraryItems" }

// SiteModelMapping 模型↔站点映射。
type SiteModelMapping struct {
	Id                      string  `db:"Id"                      json:"id"`
	SiteId                  string  `db:"SiteId"                  json:"siteId"`
	ModelLibraryItemId      string  `db:"ModelLibraryItemId"      json:"modelLibraryItemId"`
	RemoteModelName         string  `db:"RemoteModelName"         json:"remoteModelName"`
	LastStatus              string  `db:"LastStatus"              json:"lastStatus"`
	MaxConcurrency          int     `db:"MaxConcurrency"          json:"maxConcurrency"` // 0=不限
	IsEnabled               bool    `db:"IsEnabled"               json:"isEnabled"`
	ClientEmulation         string  `db:"ClientEmulation"         json:"clientEmulation"`
	ExtraHeadersJson        *string `db:"ExtraHeadersJson"        dbsecret:"1" json:"extraHeadersJson"`
	EgressProxyUrl          *string `db:"EgressProxyUrl"          dbsecret:"1" json:"egressProxyUrl"`
	OverrideReasoningEffort *string `db:"OverrideReasoningEffort" json:"overrideReasoningEffort"`
	LastCheckedAt           *DbTime `db:"LastCheckedAt"           json:"lastCheckedAt"`
}

func (SiteModelMapping) TableName() string { return "SiteModelMappings" }

// ModelHealthMonitor 健康页重点监控模型。
type ModelHealthMonitor struct {
	Id                 string `db:"Id"                 json:"id"`
	ModelLibraryItemId string `db:"ModelLibraryItemId" json:"modelLibraryItemId"`
	CreatedAt          DbTime `db:"CreatedAt"          json:"createdAt"`
}

func (ModelHealthMonitor) TableName() string { return "ModelHealthMonitors" }

// DetectionTask Cron 自动巡检任务。
type DetectionTask struct {
	Id                      string  `db:"Id"                      json:"id"`
	Name                    string  `db:"Name"                    json:"name"`
	CronExpression          string  `db:"CronExpression"          json:"cronExpression"`
	IntervalSeconds         int     `db:"IntervalSeconds"         json:"intervalSeconds"`
	SiteModelMappingId      *string `db:"SiteModelMappingId"      json:"siteModelMappingId"`
	SiteModelMappingIdsJson *string `db:"SiteModelMappingIdsJson" json:"siteModelMappingIdsJson,omitempty"`
	ScheduleConfigJson      *string `db:"ScheduleConfigJson"      json:"scheduleConfigJson,omitempty"`
	IsEnabled               bool    `db:"IsEnabled"               json:"isEnabled"`
	ModelLibraryItemId      *string `db:"ModelLibraryItemId"      json:"modelLibraryItemId"`
	CreatedAt               DbTime  `db:"CreatedAt"               json:"createdAt"`
}

func (DetectionTask) TableName() string { return "DetectionTasks" }

// DetectionTaskExecution 巡检执行记录。
type DetectionTaskExecution struct {
	Id              string  `db:"Id"             json:"id"`
	DetectionTaskId string  `db:"DetectionTaskId" json:"detectionTaskId"`
	Status          string  `db:"Status"         json:"status"` // running/completed/failed
	Summary         string  `db:"Summary"        json:"summary"`
	StartedAt       DbTime  `db:"StartedAt"      json:"startedAt"`
	FinishedAt      *DbTime `db:"FinishedAt"     json:"finishedAt"`
}

func (DetectionTaskExecution) TableName() string { return "DetectionTaskExecutions" }
