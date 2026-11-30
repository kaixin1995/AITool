package pluginsdk

import (
	"context"
	"time"
)

// JobKind 后台任务形态。
type JobKind string

const (
	JobInterval   JobKind = "interval"   // 固定间隔（上次完成后计时）
	JobCron       JobKind = "cron"       // Cron 表达式
	JobContinuous JobKind = "continuous" // 常驻 worker（ctx 取消即退出）
)

// JobFn 任务体：返回 error 仅记录观测；ctx 取消必须尽快返回。
type JobFn func(ctx context.Context) error

// JobSpec 后台任务描述（扩展点 10）。PluginID 由内核按注册来源填充。
type JobSpec struct {
	ID       string        `json:"id"` // 插件内唯一；全局键 = pluginID + "/" + id
	Kind     JobKind       `json:"kind"`
	Interval time.Duration `json:"interval,omitempty"` // JobInterval 必填；防抖下限由内核钳制
	CronSpec string        `json:"cronSpec,omitempty"` // JobCron 必填（标准 5 段）
	Run      JobFn         `json:"-"`
}

// JobStatus 任务运行观测（控制面展示）。
type JobStatus struct {
	Key            string     `json:"key"`
	PluginID       string     `json:"pluginId"`
	Kind           JobKind    `json:"kind"`
	Interval       string     `json:"interval,omitempty"`
	CronSpec       string     `json:"cronSpec,omitempty"`
	Running        bool       `json:"running"`
	LastRunAt      *time.Time `json:"lastRunAt,omitempty"`
	LastDurationMs int64      `json:"lastDurationMs,omitempty"`
	LastError      string     `json:"lastError,omitempty"`
	RunCount       int64      `json:"runCount"`
	ErrorCount     int64      `json:"errorCount"`
}

// BackgroundJobPlugin 扩展点 10：托管后台任务插件容器契约。
type BackgroundJobPlugin interface {
	Plugin
}
