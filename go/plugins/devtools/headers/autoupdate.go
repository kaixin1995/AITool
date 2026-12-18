package headers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/clientemulation"
	"github.com/kaixin1995/AITool/go/internal/clientversion"
	"github.com/kaixin1995/AITool/go/internal/headerprofile"
)

const (
	autoUpgradeHour                = 3
	autoUpgradeMinute              = 0
	autoUpgradePerProfileBudget    = 45 * time.Second
	defaultAutoUpgradePause        = 2 * time.Second
	defaultStartupAutoUpgradeDelay = 10 * time.Second
	defaultEnsureFreshCooldown     = 30 * time.Minute
	defaultEnsureFreshFailCooldown = 5 * time.Minute
	defaultEnsureFreshBudget       = 5 * time.Second
)

var (
	reFeedNpmVer        = regexp.MustCompile(`npm dist-tag latest：(\d+\.\d+(?:\.\d+)?(?:-[0-9A-Za-z][0-9A-Za-z.\-]*)?)`)
	reFeedAntigravity   = regexp.MustCompile(`官方正式版：(\d+\.\d+\.\d+)`)
	reFeedGitHubTag     = regexp.MustCompile(`release tag=([^\s]+)`)
	reFeedSemverHeading = regexp.MustCompile(`(?m)(?:^|\s|v)(\d+\.\d+\.\d+(?:-[0-9A-Za-z][0-9A-Za-z.\-]*)?)\b`)
)

// nextDailyRun 计算下一次本地时间 targetHour:targetMinute:00（严格晚于 now）。
func nextDailyRun(now time.Time, targetHour, targetMinute int) time.Time {
	loc := now.Location()
	cand := time.Date(now.Year(), now.Month(), now.Day(), targetHour, targetMinute, 0, 0, loc)
	if !cand.After(now) {
		cand = cand.AddDate(0, 0, 1)
	}
	return cand
}

func (p *Plugin) nowLocal() time.Time {
	if p.d.Now != nil {
		return p.d.Now()
	}
	return time.Now()
}

func (p *Plugin) logger() *slog.Logger {
	if p.d.Logger != nil {
		return p.d.Logger
	}
	return slog.Default()
}

func (p *Plugin) pauseDuration() time.Duration {
	if p.d.AutoUpgradePause > 0 {
		return p.d.AutoUpgradePause
	}
	if p.d.AutoUpgradePause < 0 {
		return 0
	}
	return defaultAutoUpgradePause
}

func (p *Plugin) startupAutoUpgradeDelay() time.Duration {
	if p.d.StartupAutoUpgradeDelay > 0 {
		return p.d.StartupAutoUpgradeDelay
	}
	if p.d.StartupAutoUpgradeDelay < 0 {
		return -1
	}
	return defaultStartupAutoUpgradeDelay
}

func (p *Plugin) runDailyAutoUpgradeLoop(ctx context.Context, done chan struct{}) {
	defer close(done)
	// 桌面端常在白天启停、难等到凌晨 03:00：启动后短暂延迟先异步跑一次自动升级。
	if startupDelay := p.startupAutoUpgradeDelay(); startupDelay >= 0 {
		timer := time.NewTimer(startupDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			p.safeRunAutoUpgradeOnce(ctx, "启动后")
		}
	}
	for {
		now := p.nowLocal()
		next := nextDailyRun(now, autoUpgradeHour, autoUpgradeMinute)
		wait := time.Until(next)
		if p.d.Now != nil {
			wait = next.Sub(now)
		}
		if wait < time.Second {
			wait = time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			p.safeRunAutoUpgradeOnce(ctx, "每日凌晨")
		}
	}
}

func (p *Plugin) safeRunAutoUpgradeOnce(ctx context.Context, trigger string) {
	defer func() {
		if r := recover(); r != nil {
			p.logger().Error("请求头模板定时自动升级捕获异常", "trigger", trigger, "panic", r)
		}
	}()
	logTrigger := "auto-daily"
	if trigger == "启动后" {
		logTrigger = "auto-startup"
	}
	upgraded := p.runAutoUpgradeWithTrigger(ctx, logTrigger)
	if upgraded > 0 {
		p.logger().Info("请求头模板自动升级完成", "trigger", trigger, "upgradedCount", upgraded)
	}
}

// EnsureProfileFresh 按需刷新单个客户端请求头模板到官方发布源最新版本（带短超时与冷却期）。
// 仅走确定性官方发布源，不调用 AI，不阻塞主流程；成功升级时立即刷新元数据缓存并返回 true。
func (p *Plugin) EnsureProfileFresh(ctx context.Context, profileKey string) bool {
	if p == nil || p.d.Catalog == nil || p.d.ReleaseFeed == nil {
		return false
	}
	key := strings.ToLower(strings.TrimSpace(profileKey))
	if key == "" {
		return false
	}
	now := p.nowLocal()
	p.freshMu.Lock()
	if p.freshCooldownUntil == nil {
		p.freshCooldownUntil = make(map[string]time.Time)
	}
	if until, ok := p.freshCooldownUntil[key]; ok && now.Before(until) {
		p.freshMu.Unlock()
		return false
	}
	// 先占短租约，防止并发请求重复打官方发布源。
	p.freshCooldownUntil[key] = now.Add(defaultEnsureFreshBudget)
	p.freshMu.Unlock()

	prof, err := p.d.Catalog.GetByKey(profileKey)
	if err != nil || prof == nil || !prof.IsEnabled || prof.HeadersJson == nil || strings.TrimSpace(*prof.HeadersJson) == "" {
		p.setFreshCooldown(key, p.nowLocal().Add(defaultEnsureFreshFailCooldown))
		return false
	}
	fctx, cancel := context.WithTimeout(ctx, defaultEnsureFreshBudget)
	defer cancel()

	upgraded, feedOK := p.upgradeSingleProfileMode(fctx, *prof, false, "auto-fresh")
	if feedOK {
		p.setFreshCooldown(key, p.nowLocal().Add(defaultEnsureFreshCooldown))
	} else {
		p.setFreshCooldown(key, p.nowLocal().Add(defaultEnsureFreshFailCooldown))
	}
	if upgraded && p.d.Metadata != nil {
		p.d.Metadata.Invalidate()
	}
	return upgraded
}

func (p *Plugin) setFreshCooldown(key string, until time.Time) {
	p.freshMu.Lock()
	if p.freshCooldownUntil == nil {
		p.freshCooldownUntil = make(map[string]time.Time)
	}
	p.freshCooldownUntil[key] = until
	p.freshMu.Unlock()
}

// RunAutoUpgradeOnce 在后台串行遍历所有已启用的请求头模板，发现新版本后自动替换版本号并落盘。
// 全程使用独立超时上下文且每个模板间留有短暂间隔，不阻塞主链路与其他功能。
func (p *Plugin) RunAutoUpgradeOnce(ctx context.Context) int {
	return p.runAutoUpgradeWithTrigger(ctx, "auto-daily")
}

func (p *Plugin) runAutoUpgradeWithTrigger(ctx context.Context, trigger string) int {
	if p.d.Catalog == nil || p.d.ReleaseFeed == nil {
		return 0
	}
	profiles, err := p.d.Catalog.GetAll()
	if err != nil {
		p.logger().Warn("请求头模板自动升级跳过：读取档案失败", "error", err)
		return 0
	}
	pause := p.pauseDuration()
	upgraded := 0
	for i, prof := range profiles {
		if ctx.Err() != nil {
			break
		}
		if !prof.IsEnabled || prof.HeadersJson == nil || strings.TrimSpace(*prof.HeadersJson) == "" {
			continue
		}
		if i > 0 && pause > 0 {
			select {
			case <-ctx.Done():
				return upgraded
			case <-time.After(pause):
			}
		}
		pctx, cancel := context.WithTimeout(ctx, autoUpgradePerProfileBudget)
		ok, _ := p.upgradeSingleProfileMode(pctx, prof, true, trigger)
		cancel()
		if ok {
			upgraded++
		}
	}
	if upgraded > 0 && p.d.Metadata != nil {
		p.d.Metadata.Invalidate()
	}
	return upgraded
}

func (p *Plugin) upgradeSingleProfileMode(ctx context.Context, prof headerprofile.Profile, allowAI bool, trigger string) (upgraded bool, feedOK bool) {
	startedAt := time.Now().UTC()
	hdrs, err := prof.HeaderMap()
	if err != nil || len(hdrs) == 0 {
		return false, false
	}
	userAgent := findHeaderCI(hdrs, "User-Agent")
	curVer := clientversion.ExtractVersion(userAgent)
	if curVer == "" {
		return false, false
	}

	// 1. ClaudeCodeDesktop 走多源探测（CLI + Desktop 各自升级，不冲突才升级 CLI）。
	if strings.EqualFold(prof.Key, headerprofile.KeyClaudeCodeDesktop) {
		ok := p.upgradeClaudeDesktopProfile(ctx, prof, hdrs, userAgent, curVer, trigger, startedAt)
		return ok, true
	}

	// 2. 其余模板优先从官方发布源确定性解析最新版本（零 AI 消耗，不影响代理流量）；
	//    无确定性结果时按需回退 AI 查版（若已配置默认 AI 助手且允许 AI 回退）。
	feed := p.d.ReleaseFeed.Lookup(ctx, prof.Key)
	latest := extractLatestVersionFromFeed(prof.Key, feed)
	var aiAttempts []AiCallAttemptTrace
	var aiDur int64
	if latest == "" && allowAI && p.d.AiComplete != nil {
		// 官方发布源抓取失败时严禁仅凭 AI 记忆自动改写并落盘，避免幻觉版本号污染线上请求头。
		if !feed.Success {
			if len(feed.Probes) > 0 && trigger != "auto-fresh" {
				p.recordAutoLog(prof, trigger, startedAt, curVer, "", false, false, "failed", "官方发布源探测失败，已跳过自动升级", feed.DurationMs, feed.Cached, feed.Probes, 0, nil)
			}
			return false, false
		}
		aiStart := time.Now()
		aiVer, ok, traces := p.queryAiVersionForAutoUpgrade(ctx, prof, userAgent, curVer, feed)
		aiDur = time.Since(aiStart).Milliseconds()
		aiAttempts = traces
		if ok {
			latest = aiVer
		}
	}
	if latest == "" || clientversion.CompareVersions(latest, curVer) <= 0 {
		if len(aiAttempts) > 0 && trigger != "auto-fresh" {
			p.recordAutoLog(prof, trigger, startedAt, curVer, latest, false, true, "succeeded", "自动检查完成：当前已是最新或未发现更高版本", feed.DurationMs, feed.Cached, feed.Probes, aiDur, aiAttempts)
		}
		return false, feed.Success
	}

	proposedJSON, changed := buildUpgradedHeadersJSON(hdrs, userAgent, curVer, latest)
	if !changed || clientemulation.ValidateHeadersJSON(proposedJSON) != nil {
		return false, feed.Success
	}
	if _, uerr := p.d.Catalog.Update(prof.Id, func(cur *headerprofile.Profile) {
		cp := proposedJSON
		cur.HeadersJson = &cp
	}); uerr != nil {
		p.logger().Warn("请求头模板自动升级写回失败", "key", prof.Key, "from", curVer, "to", latest, "error", uerr)
		p.recordAutoLog(prof, trigger, startedAt, curVer, latest, false, false, "failed", "自动升级写回失败: "+uerr.Error(), feed.DurationMs, feed.Cached, feed.Probes, aiDur, aiAttempts)
		return false, feed.Success
	}
	p.logger().Info("请求头模板已自动升级到最新版本", "key", prof.Key, "from", curVer, "to", latest)
	p.recordAutoLog(prof, trigger, startedAt, curVer, latest, true, false, "succeeded", fmt.Sprintf("已自动升级：%s → %s", curVer, latest), feed.DurationMs, feed.Cached, feed.Probes, aiDur, aiAttempts)
	return true, true
}

func (p *Plugin) upgradeClaudeDesktopProfile(ctx context.Context, prof headerprofile.Profile, hdrs map[string]string, userAgent, curVer, trigger string, startedAt time.Time) bool {
	feedStart := time.Now()
	sources := p.d.ReleaseFeed.LookupClaudeDesktop(ctx)
	feedDur := time.Since(feedStart).Milliseconds()
	probes := make([]ReleaseSourceProbe, 0, len(sources))
	for _, s := range sources {
		pr := ReleaseSourceProbe{Key: s.Key, Label: s.Label, URL: s.URL, HttpStatus: s.HttpStatus, DurationMs: s.DurationMs}
		if s.Version != nil && *s.Version != "" {
			pr.Status = "ok"
			pr.ParsedInfo = *s.Version
		} else {
			pr.Status = "failed"
			if s.Error != nil {
				pr.Error = *s.Error
			}
		}
		probes = append(probes, pr)
	}
	var cli, npm, desk string
	for _, s := range sources {
		if s.Version == nil || strings.TrimSpace(*s.Version) == "" {
			continue
		}
		switch s.Key {
		case "cli":
			cli = strings.TrimSpace(*s.Version)
		case "npm":
			npm = strings.TrimSpace(*s.Version)
		case "desktop":
			desk = strings.TrimSpace(*s.Version)
		}
	}
	cliSourcesMismatch := cli != "" && npm != "" && cli != npm
	latestCLI := ""
	if cliSourcesMismatch {
		latestCLI = ""
	} else if cli != "" {
		latestCLI = cli
	} else if npm != "" {
		latestCLI = npm
	}
	curDesk := strings.TrimSpace(findHeaderCI(hdrs, "Anthropic-Client-Version"))
	updated := make(map[string]string, len(hdrs))
	cliUpgraded := false
	deskUpgraded := false
	for k, v := range hdrs {
		nv := v
		if strings.EqualFold(k, "User-Agent") && latestCLI != "" && clientversion.CompareVersions(latestCLI, curVer) > 0 {
			nv = clientversion.ReplaceProductVersions(userAgent, curVer, latestCLI)
			if nv != v {
				cliUpgraded = true
			}
		} else if strings.EqualFold(k, "Anthropic-Client-Version") && curDesk != "" && desk != "" && clientversion.CompareVersions(desk, curDesk) > 0 {
			nv = desk
			if nv != v {
				deskUpgraded = true
			}
		}
		updated[k] = nv
	}
	if !cliUpgraded && !deskUpgraded {
		return false
	}
	b, err := json.MarshalIndent(updated, "", "  ")
	if err != nil {
		return false
	}
	proposedJSON := string(b)
	if clientemulation.ValidateHeadersJSON(proposedJSON) != nil {
		return false
	}

	effectiveCLI := curVer
	if cliUpgraded {
		effectiveCLI = latestCLI
	}
	effectiveDesk := curDesk
	if deskUpgraded {
		effectiveDesk = desk
	}
	logCurVer, logLatestVer := curVer, latestCLI
	if !cliUpgraded && deskUpgraded {
		logCurVer, logLatestVer = curDesk, desk
	}

	if _, uerr := p.d.Catalog.Update(prof.Id, func(cur *headerprofile.Profile) {
		cp := proposedJSON
		cur.HeadersJson = &cp
	}); uerr != nil {
		p.logger().Warn("ClaudeCodeDesktop 模板自动升级写回失败", "error", uerr)
		p.recordAutoLog(prof, trigger, startedAt, logCurVer, logLatestVer, false, false, "failed", "自动升级写回失败: "+uerr.Error(), feedDur, false, probes, 0, nil)
		return false
	}

	var cliPart string
	switch {
	case cliUpgraded:
		cliPart = fmt.Sprintf("CLI %s→%s", curVer, latestCLI)
	case cliSourcesMismatch:
		cliPart = fmt.Sprintf("CLI 保持 %s（发布源暂未对齐）", curVer)
	default:
		cliPart = fmt.Sprintf("CLI 保持 %s", curVer)
	}
	parts := []string{cliPart}
	if deskUpgraded {
		parts = append(parts, fmt.Sprintf("Desktop %s→%s", curDesk, desk))
	} else if curDesk != "" {
		parts = append(parts, fmt.Sprintf("Desktop 保持 %s", curDesk))
	}
	summary := fmt.Sprintf("ClaudeCodeDesktop 自动升级（%s）", strings.Join(parts, "，"))

	p.logger().Info("ClaudeCodeDesktop 模板已自动升级", "cliFrom", curVer, "cliTo", effectiveCLI, "desktopFrom", curDesk, "desktopTo", effectiveDesk)
	p.recordAutoLog(prof, trigger, startedAt, logCurVer, logLatestVer, true, false, "succeeded", summary, feedDur, false, probes, 0, nil)
	return true
}

func (p *Plugin) recordAutoLog(
	prof headerprofile.Profile,
	trigger string,
	startedAt time.Time,
	curVer, latestVer string,
	changed, upToDate bool,
	status, summary string,
	feedDur int64,
	feedCached bool,
	probes []ReleaseSourceProbe,
	aiDur int64,
	aiAttempts []AiCallAttemptTrace,
) {
	if p == nil || p.tracker == nil {
		return
	}
	fin := time.Now().UTC()
	dur := fin.Sub(startedAt).Milliseconds()
	if dur < 0 {
		dur = 0
	}
	errMsg := ""
	if status == "failed" {
		errMsg = summary
	}
	p.tracker.RecordLog(VersionCheckLogEntry{
		Trigger:        trigger,
		ProfileID:      prof.Id,
		ProfileKey:     prof.Key,
		ProfileName:    prof.Name,
		Status:         status,
		StartedAt:      startedAt,
		FinishedAt:     &fin,
		DurationMs:     dur,
		CurrentVersion: curVer,
		LatestVersion:  latestVer,
		Changed:        changed,
		UpToDate:       upToDate,
		Summary:        summary,
		Error:          errMsg,
		FeedDurationMs: feedDur,
		FeedCached:     feedCached,
		FeedSources:    probes,
		AiDurationMs:   aiDur,
		AiAttempts:     aiAttempts,
	})
}

func (p *Plugin) queryAiVersionForAutoUpgrade(ctx context.Context, prof headerprofile.Profile, userAgent, curVer string, feed ReleaseFeedResult) (string, bool, []AiCallAttemptTrace) {
	var prompt string
	if feed.Success {
		prompt = fmt.Sprintf("下面是从客户端「%s」（标识：%s）官方更新页提取的文本摘要（来自 %s）。\n%s\n\n当前 User-Agent：%s\n当前使用的版本：%s\n\n请只根据上面的摘要归纳：\n1. version 填该客户端已发布的最新版本（允许灰度版 [灰度中]、测试版、beta、alpha、rc、preview 等预发布版本；去掉 v / rust-v 等 tag 前缀，只留版本号本身，如 5.12.2 或 0.149.0-alpha.4；没有比当前版本更新的版本时，填当前版本号）。\n2. 只要摘要中存在比当前版本更新的版本（包括灰度版/测试版/预发布版），就应返回该最新版本并将 known 填 true；确实没有更新时 known 填 true 并填当前版本号。\n3. note 用一句话说明依据。\n4. 只输出一个 JSON 对象：{\"version\":\"x.y.z\",\"known\":true,\"note\":\"一句话说明\"}。",
			prof.Name, prof.Key, feed.SourceLabels, feed.Facts, userAgent, curVer)
	} else {
		prompt = fmt.Sprintf("请告诉我以下软件客户端当前官方最新发布的版本号（允许灰度版、测试版、beta、alpha、rc、preview 等已公开发布的版本）。\n\n客户端名称：%s（标识：%s）\n当前 User-Agent：%s\n当前使用的版本：%s\n\n只输出一个 JSON 对象：{\"version\":\"x.y.z\",\"known\":true,\"note\":\"一句话说明\"}。",
			prof.Name, prof.Key, userAgent, curVer)
	}
	var traces []AiCallAttemptTrace
	aiCtx := WithAiCallPurpose(ctx, "header-auto-upgrade:"+prof.Key)
	aiCtx = WithAiCallObserver(aiCtx, func(ev AiCallAttemptTrace) {
		for i := range traces {
			if traces[i].AttemptIndex == ev.AttemptIndex {
				traces[i] = ev
				return
			}
		}
		traces = append(traces, ev)
	})
	aiText, err := p.d.AiComplete(aiCtx, prompt)
	if err != nil {
		return "", false, traces
	}
	parsed := extractJSONBlock(aiText)
	var verInfo struct {
		Version any `json:"version"`
		Known   any `json:"known"`
	}
	if json.Unmarshal([]byte(parsed), &verInfo) != nil {
		return "", false, traces
	}
	rawVer := ""
	switch v := verInfo.Version.(type) {
	case string:
		rawVer = v
	case float64:
		rawVer = fmt.Sprintf("%g", v)
	}
	latest := normalizeVersionTag(rawVer)
	if latest == "" {
		return "", false, traces
	}
	if feed.Success {
		if !strings.EqualFold(latest, curVer) && !strings.Contains(strings.ToLower(feed.Facts), strings.ToLower(latest)) {
			return "", false, traces
		}
		return latest, true, traces
	}
	if !parseBoolAny(verInfo.Known) {
		return "", false, traces
	}
	return latest, true, traces
}

// extractLatestVersionFromFeed 从已知官方发布源摘要直接解析最高版本号（含灰度/测试/预发布版）。
func extractLatestVersionFromFeed(profileKey string, feed ReleaseFeedResult) string {
	if !feed.Success || strings.TrimSpace(feed.Facts) == "" {
		return ""
	}
	best := ""
	consider := func(raw string) {
		v := normalizeVersionTag(raw)
		if v == "" {
			return
		}
		if best == "" || clientversion.CompareVersions(v, best) > 0 {
			best = v
		}
	}

	// 1) Antigravity 精确格式
	for _, m := range reFeedAntigravity.FindAllStringSubmatch(feed.Facts, -1) {
		if len(m) > 1 {
			consider(m[1])
		}
	}
	// 2) npm dist-tag latest
	for _, m := range reFeedNpmVer.FindAllStringSubmatch(feed.Facts, -1) {
		if len(m) > 1 {
			consider(m[1])
		}
	}
	// 3) GitHub Releases（包含 prerelease tag，如 rust-v0.154.0-alpha.1）
	for _, m := range reFeedGitHubTag.FindAllStringSubmatch(feed.Facts, -1) {
		if len(m) > 1 {
			tag := normalizeVersionTag(m[1])
			if v := clientversion.ExtractVersion("x/" + tag); v != "" {
				consider(v)
			}
		}
	}
	if best != "" {
		return best
	}

	// 4) WorkBuddy CN / Global 官方 Changelog：正文顶部即为最新版本标题（含 [灰度中]）
	k := strings.ToLower(strings.TrimSpace(profileKey))
	if k == "workbuddy" || k == "workbuddyglobal" {
		if m := reFeedSemverHeading.FindStringSubmatch(feed.Facts); len(m) > 1 {
			return m[1]
		}
	}
	return ""
}

func buildUpgradedHeadersJSON(hdrs map[string]string, userAgent, curVer, latest string) (string, bool) {
	updated := make(map[string]string, len(hdrs))
	changed := false
	for k, v := range hdrs {
		nv := v
		if strings.EqualFold(k, "User-Agent") {
			nv = clientversion.ReplaceProductVersions(userAgent, curVer, latest)
		} else if strings.EqualFold(strings.TrimSpace(v), curVer) {
			nv = latest
		}
		if nv != v {
			changed = true
		}
		updated[k] = nv
	}
	if !changed {
		return "", false
	}
	b, err := json.MarshalIndent(updated, "", "  ")
	if err != nil {
		return "", false
	}
	return string(b), true
}
