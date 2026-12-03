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
	autoUpgradeHour             = 3
	autoUpgradeMinute           = 0
	autoUpgradePerProfileBudget = 45 * time.Second
	defaultAutoUpgradePause     = 2 * time.Second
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

func (p *Plugin) runDailyAutoUpgradeLoop(ctx context.Context, done chan struct{}) {
	defer close(done)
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
			p.safeRunAutoUpgradeOnce(ctx)
		}
	}
}

func (p *Plugin) safeRunAutoUpgradeOnce(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			p.logger().Error("请求头模板定时自动升级捕获异常", "panic", r)
		}
	}()
	upgraded := p.RunAutoUpgradeOnce(ctx)
	if upgraded > 0 {
		p.logger().Info("请求头模板每日凌晨自动升级完成", "upgradedCount", upgraded)
	}
}

// RunAutoUpgradeOnce 在后台串行遍历所有已启用的请求头模板，发现新版本后自动替换版本号并落盘。
// 全程使用独立超时上下文且每个模板间留有短暂间隔，不阻塞主链路与其他功能。
func (p *Plugin) RunAutoUpgradeOnce(ctx context.Context) int {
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
		ok := p.upgradeSingleProfile(pctx, prof)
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

func (p *Plugin) upgradeSingleProfile(ctx context.Context, prof headerprofile.Profile) bool {
	hdrs, err := prof.HeaderMap()
	if err != nil || len(hdrs) == 0 {
		return false
	}
	userAgent := findHeaderCI(hdrs, "User-Agent")
	curVer := clientversion.ExtractVersion(userAgent)
	if curVer == "" {
		return false
	}

	// 1. ClaudeCodeDesktop 走多源探测（CLI + Desktop 各自升级，不冲突才升级 CLI）。
	if strings.EqualFold(prof.Key, headerprofile.KeyClaudeCodeDesktop) {
		return p.upgradeClaudeDesktopProfile(ctx, prof, hdrs, userAgent, curVer)
	}

	// 2. 其余模板优先从官方发布源确定性解析最新版本（零 AI 消耗，不影响代理流量）；
	//    无确定性结果时再回退 AI 查版（若已配置默认 AI 助手）。
	feed := p.d.ReleaseFeed.Lookup(ctx, prof.Key)
	latest := extractLatestVersionFromFeed(prof.Key, feed)
	if latest == "" && p.d.AiComplete != nil {
		if !feed.Success && (strings.EqualFold(prof.Key, headerprofile.KeyAntigravity) || strings.EqualFold(prof.Key, headerprofile.KeyAntigravityDesktop)) {
			return false
		}
		aiVer, ok := p.queryAiVersionForAutoUpgrade(ctx, prof, userAgent, curVer, feed)
		if ok {
			latest = aiVer
		}
	}
	if latest == "" || clientversion.CompareVersions(latest, curVer) <= 0 {
		return false
	}

	proposedJSON, changed := buildUpgradedHeadersJSON(hdrs, userAgent, curVer, latest)
	if !changed || clientemulation.ValidateHeadersJSON(proposedJSON) != nil {
		return false
	}
	if _, uerr := p.d.Catalog.Update(prof.Id, func(cur *headerprofile.Profile) {
		cp := proposedJSON
		cur.HeadersJson = &cp
	}); uerr != nil {
		p.logger().Warn("请求头模板自动升级写回失败", "key", prof.Key, "from", curVer, "to", latest, "error", uerr)
		return false
	}
	p.logger().Info("请求头模板已自动升级到最新版本", "key", prof.Key, "from", curVer, "to", latest)
	return true
}

func (p *Plugin) upgradeClaudeDesktopProfile(ctx context.Context, prof headerprofile.Profile, hdrs map[string]string, userAgent, curVer string) bool {
	sources := p.d.ReleaseFeed.LookupClaudeDesktop(ctx)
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
	latestCLI := ""
	if cli != "" && npm != "" && cli != npm {
		latestCLI = ""
	} else if cli != "" {
		latestCLI = cli
	} else if npm != "" {
		latestCLI = npm
	}
	curDesk := strings.TrimSpace(findHeaderCI(hdrs, "Anthropic-Client-Version"))
	updated := make(map[string]string, len(hdrs))
	changed := false
	for k, v := range hdrs {
		nv := v
		if strings.EqualFold(k, "User-Agent") && latestCLI != "" && clientversion.CompareVersions(latestCLI, curVer) > 0 {
			nv = clientversion.ReplaceProductVersions(userAgent, curVer, latestCLI)
			if nv != v {
				changed = true
			}
		} else if strings.EqualFold(k, "Anthropic-Client-Version") && curDesk != "" && desk != "" && clientversion.CompareVersions(desk, curDesk) > 0 {
			nv = desk
			changed = true
		}
		updated[k] = nv
	}
	if !changed {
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
	if _, uerr := p.d.Catalog.Update(prof.Id, func(cur *headerprofile.Profile) {
		cp := proposedJSON
		cur.HeadersJson = &cp
	}); uerr != nil {
		p.logger().Warn("ClaudeCodeDesktop 模板自动升级写回失败", "error", uerr)
		return false
	}
	p.logger().Info("ClaudeCodeDesktop 模板已自动升级", "cliFrom", curVer, "cliTo", latestCLI, "desktopFrom", curDesk, "desktopTo", desk)
	return true
}

func (p *Plugin) queryAiVersionForAutoUpgrade(ctx context.Context, prof headerprofile.Profile, userAgent, curVer string, feed ReleaseFeedResult) (string, bool) {
	var prompt string
	if feed.Success {
		prompt = fmt.Sprintf("下面是从客户端「%s」（标识：%s）官方更新页提取的文本摘要（来自 %s）。\n%s\n\n当前 User-Agent：%s\n当前使用的版本：%s\n\n请只根据上面的摘要归纳：\n1. version 填该客户端已发布的最新版本（允许灰度版 [灰度中]、测试版、beta、alpha、rc、preview 等预发布版本；去掉 v / rust-v 等 tag 前缀，只留版本号本身，如 5.12.2 或 0.149.0-alpha.4；没有比当前版本更新的版本时，填当前版本号）。\n2. 只要摘要中存在比当前版本更新的版本（包括灰度版/测试版/预发布版），就应返回该最新版本并将 known 填 true；确实没有更新时 known 填 true 并填当前版本号。\n3. note 用一句话说明依据。\n4. 只输出一个 JSON 对象：{\"version\":\"x.y.z\",\"known\":true,\"note\":\"一句话说明\"}。",
			prof.Name, prof.Key, feed.SourceLabels, feed.Facts, userAgent, curVer)
	} else {
		prompt = fmt.Sprintf("请告诉我以下软件客户端当前官方最新发布的版本号（允许灰度版、测试版、beta、alpha、rc、preview 等已公开发布的版本）。\n\n客户端名称：%s（标识：%s）\n当前 User-Agent：%s\n当前使用的版本：%s\n\n只输出一个 JSON 对象：{\"version\":\"x.y.z\",\"known\":true,\"note\":\"一句话说明\"}。",
			prof.Name, prof.Key, userAgent, curVer)
	}
	aiText, err := p.d.AiComplete(ctx, prompt)
	if err != nil {
		return "", false
	}
	parsed := extractJSONBlock(aiText)
	var verInfo struct {
		Version any `json:"version"`
		Known   any `json:"known"`
	}
	if json.Unmarshal([]byte(parsed), &verInfo) != nil {
		return "", false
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
		return "", false
	}
	if feed.Success {
		if !strings.EqualFold(latest, curVer) && !strings.Contains(strings.ToLower(feed.Facts), strings.ToLower(latest)) {
			return "", false
		}
		return latest, true
	}
	if !parseBoolAny(verInfo.Known) {
		return "", false
	}
	return latest, true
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
