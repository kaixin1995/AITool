package detection

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

const PluginID = "aitool.admin.observability.detection"

// Deps 插件依赖。
type Deps struct {
	Writer    *sql.DB
	Reader    *sql.DB
	Forwarder TargetForwarder
	RecordLog UsageRecorder
	Now       func() time.Time
	Logger    *slog.Logger
}

// Plugin 模型可用性检测与定时巡检任务插件。
type Plugin struct {
	probe *ProbeService
	sched *TaskScheduler
	queue *BackgroundTaskQueue
	admin *AdminAPI
}

func NewPlugin(d Deps) *Plugin {
	l := d.Logger
	if l == nil {
		l = slog.Default()
	}
	probe := &ProbeService{
		Writer:    d.Writer,
		Reader:    d.Reader,
		Forwarder: d.Forwarder,
		RecordLog: d.RecordLog,
		Now:       d.Now,
		Logger:    l,
	}
	sched := NewTaskScheduler(d.Writer, d.Reader, probe, l)
	if d.Now != nil {
		sched.Now = d.Now
	}
	queue := NewBackgroundTaskQueue(l)
	admin := NewAdminAPI(d.Writer, d.Reader, probe, sched, queue, l)
	if d.Now != nil {
		admin.Now = d.Now
	}
	return &Plugin{probe: probe, sched: sched, queue: queue, admin: admin}
}

func (p *Plugin) Probe() *ProbeService         { return p.probe }
func (p *Plugin) Scheduler() *TaskScheduler    { return p.sched }
func (p *Plugin) Admin() *AdminAPI             { return p.admin }
func (p *Plugin) Queue() *BackgroundTaskQueue  { return p.queue }

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:       PluginID,
		Name:     "模型可用性检测与定时巡检",
		Version:  "1.0.0",
		Category: pluginsdk.CategoryAdmin,
		Capabilities: []pluginsdk.Capability{
			pluginsdk.CapNetworkOutbound,
			pluginsdk.CapStorageRead,
			pluginsdk.CapStorageWrite,
			pluginsdk.CapAdminRoutes,
			pluginsdk.CapBackgroundJobs,
		},
		DefaultEnabled: true,
		Description:    "模型-站点矩阵检测（支持探测已禁用站点）、批量任务进度流与 5 秒抖动定时检测任务。",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: AdminDetectionPrefix, Mount: p.admin.MountDetection})
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: AdminDetectionTasksPrefix, Mount: p.admin.MountTasks})
	return nil
}

func (p *Plugin) Start(ctx context.Context, rt pluginsdk.Runtime) error {
	_ = p.sched.MigrateLegacyCronTasks(ctx)
	_ = p.sched.RecoverInterruptedExecutions(ctx)
	if rt == nil {
		return nil
	}
	return rt.ScheduleJob(pluginsdk.JobSpec{
		ID:       "detection-task-scheduler",
		Kind:     pluginsdk.JobInterval,
		Interval: schedulerTickPeriod,
		Run:      p.sched.Tick,
	})
}

func (p *Plugin) Reload(context.Context, json.RawMessage) error { return nil }
func (p *Plugin) Stop(context.Context) error {
	p.queue.Close()
	return nil
}

var _ pluginsdk.Plugin = (*Plugin)(nil)
