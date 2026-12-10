package kernel

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	cronlib "github.com/robfig/cron/v3"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// jobState 单任务的运行时状态。
type jobState struct {
	spec     pluginsdk.JobSpec
	pluginID string
	ctx      context.Context
	cancel   context.CancelFunc
	status   pluginsdk.JobStatus
	running  atomic.Bool
	manualWg sync.WaitGroup
}

// JobScheduler 统一后台任务托管：Interval/Cron/Continuous 三形态，
// 优雅取消、防重入、运行观测、手动触发；插件停用即整体取消。
type JobScheduler struct {
	mu      sync.RWMutex
	jobs    map[string]*jobState
	cron    *cronlib.Cron
	cronIDs map[string]cronlib.EntryID
	logger  *slog.Logger
	wg      sync.WaitGroup
	stopped bool
}

const (
	// minJobInterval 技术下限（10ms，供测试与极高频内部任务）；业务层巡检等另有更高钳制。
	minJobInterval = 10 * time.Millisecond
	maxJobsPerKey  = 1024
)

// slogCronLogger 适配 robfig/cron 的 Logger 接口到 slog。
type slogCronLogger struct{ l *slog.Logger }

func (s slogCronLogger) Info(msg string, keysAndValues ...interface{}) {
	if s.l != nil {
		s.l.Info("cron: "+msg, keysAndValues...)
	}
}
func (s slogCronLogger) Error(err error, msg string, keysAndValues ...interface{}) {
	if s.l != nil {
		kv := append([]any{"error", err}, keysAndValues...)
		s.l.Error("cron: "+msg, kv...)
	}
}

func newJobScheduler(logger *slog.Logger) *JobScheduler {
	return &JobScheduler{
		jobs:    make(map[string]*jobState),
		cronIDs: make(map[string]cronlib.EntryID),
		cron:    cronlib.New(cronlib.WithChain(cronlib.Recover(slogCronLogger{l: logger}))),
		logger:  logger,
	}
}

// Start 启动 Cron 调度器。
func (s *JobScheduler) Start() { s.cron.Start() }

// Stop 取消全部任务并等待退出。
func (s *JobScheduler) Stop() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	states := make([]*jobState, 0, len(s.jobs))
	for _, j := range s.jobs {
		if j.cancel != nil {
			j.cancel()
		}
		states = append(states, j)
	}
	s.jobs = make(map[string]*jobState)
	s.cronIDs = make(map[string]cronlib.EntryID)
	cronCtx := s.cron.Stop()
	s.mu.Unlock()
	s.wg.Wait()
	<-cronCtx.Done()
	for _, j := range states {
		j.manualWg.Wait()
	}
}

// Add 注册任务（interval 下限 1s；cron 用标准 5 段解析）。
func (s *JobScheduler) Add(pluginID string, spec pluginsdk.JobSpec) error {
	if spec.ID == "" || spec.Run == nil {
		return fmt.Errorf("kernel: 任务缺少 ID 或 Run")
	}
	key := pluginID + "/" + spec.ID
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return fmt.Errorf("kernel: 调度器已停止，拒绝注册任务 %s", key)
	}
	if _, dup := s.jobs[key]; dup {
		return fmt.Errorf("kernel: 任务重复注册: %s", key)
	}
	if len(s.jobs) >= maxJobsPerKey {
		return fmt.Errorf("kernel: 任务数量超上限 %d", maxJobsPerKey)
	}

	js := &jobState{
		spec:     spec,
		pluginID: pluginID,
		status:   pluginsdk.JobStatus{Key: key, PluginID: pluginID, Kind: spec.Kind, Interval: spec.Interval.String(), CronSpec: spec.CronSpec},
	}
	ctx, cancel := context.WithCancel(context.Background())
	js.ctx = ctx
	js.cancel = cancel

	switch spec.Kind {
	case pluginsdk.JobInterval:
		if spec.Interval < minJobInterval {
			cancel()
			return fmt.Errorf("kernel: 任务 %s 间隔低于下限 %s", key, minJobInterval)
		}
		s.jobs[key] = js
		s.wg.Add(1)
		go s.runInterval(ctx, js)
	case pluginsdk.JobCron:
		entryID, err := s.cron.AddFunc(spec.CronSpec, func() { s.runOnce(js) })
		if err != nil {
			cancel()
			return fmt.Errorf("kernel: 任务 %s cron 解析失败: %w", key, err)
		}
		s.jobs[key] = js
		s.cronIDs[key] = entryID
	case pluginsdk.JobContinuous:
		s.jobs[key] = js
		s.wg.Add(1)
		go s.runContinuous(ctx, js)
	default:
		cancel()
		return fmt.Errorf("kernel: 任务 %s 未知形态 %s", key, spec.Kind)
	}
	return nil
}

// RemoveByPlugin 插件停用时取消其全部任务。
func (s *JobScheduler) RemoveByPlugin(pluginID string) {
	s.mu.Lock()
	var cancels []context.CancelFunc
	var keys []string
	for key, j := range s.jobs {
		if j.pluginID == pluginID {
			if j.cancel != nil {
				cancels = append(cancels, j.cancel)
			}
			if id, ok := s.cronIDs[key]; ok {
				s.cron.Remove(id)
				delete(s.cronIDs, key)
			}
			delete(s.jobs, key)
			keys = append(keys, key)
		}
	}
	s.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

// Trigger 手动立即执行一次（不与周期执行并发）。
func (s *JobScheduler) Trigger(pluginID, id string) error {
	key := pluginID + "/" + id
	s.mu.RLock()
	js, ok := s.jobs[key]
	s.mu.RUnlock()
	if !ok {
		return fmt.Errorf("kernel: 任务不存在: %s", key)
	}
	if !js.running.CompareAndSwap(false, true) {
		return fmt.Errorf("kernel: 任务 %s 正在运行", key)
	}
	js.manualWg.Add(1)
	go func() {
		defer js.manualWg.Done()
		defer js.running.Store(false)
		s.execute(js)
	}()
	return nil
}

// StatusList 全部任务观测快照。
func (s *JobScheduler) StatusList() []pluginsdk.JobStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]pluginsdk.JobStatus, 0, len(s.jobs))
	for _, j := range s.jobs {
		st := j.status
		st.Running = j.running.Load()
		out = append(out, st)
	}
	return out
}

func (s *JobScheduler) runInterval(ctx context.Context, js *jobState) {
	defer s.wg.Done()
	t := time.NewTimer(js.spec.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if js.running.CompareAndSwap(false, true) {
				s.execute(js)
				js.running.Store(false)
			}
			t.Reset(js.spec.Interval)
		}
	}
}

func (s *JobScheduler) runContinuous(ctx context.Context, js *jobState) {
	defer s.wg.Done()
	js.running.Store(true)
	defer js.running.Store(false)
	defer func() {
		if r := recover(); r != nil && s.logger != nil {
			s.logger.Error("kernel: 常驻任务 panic", "job", js.status.Key, "panic", r)
		}
	}()
	if err := js.spec.Run(ctx); err != nil && s.logger != nil && ctx.Err() == nil {
		s.logger.Warn("kernel: 常驻任务退出", "job", js.status.Key, "error", err)
	}
}

func (s *JobScheduler) runOnce(js *jobState) {
	if !js.running.CompareAndSwap(false, true) {
		return // 防重入：上一次未完成跳过本轮
	}
	s.execute(js)
	js.running.Store(false)
}

func (s *JobScheduler) execute(js *jobState) {
	start := time.Now()
	runCtx := js.ctx
	if runCtx == nil {
		runCtx = context.Background()
	}
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		return js.spec.Run(runCtx)
	}()
	dur := time.Since(start)
	s.mu.Lock()
	js.status.LastRunAt = nowPtr()
	js.status.LastDurationMs = dur.Milliseconds()
	js.status.RunCount++
	if err != nil {
		js.status.ErrorCount++
		js.status.LastError = err.Error()
	}
	s.mu.Unlock()
	if err != nil && s.logger != nil {
		s.logger.Warn("kernel: 后台任务执行失败", "job", js.status.Key, "error", err, "duration_ms", dur.Milliseconds())
	}
}
