// Package headers 实现客户端请求头模板档案管理、模板预览及发布源版本探测插件（G9.2 devtools.headers）。
package headers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// DesktopVersionSource Claude Desktop 多源版本探查明细。
type DesktopVersionSource struct {
	Key        string  `json:"key"`
	Label      string  `json:"label"`
	URL        string  `json:"url,omitempty"`
	Version    *string `json:"version"`
	Error      *string `json:"error"`
	HttpStatus int     `json:"httpStatus,omitempty"`
	DurationMs int64   `json:"durationMs,omitempty"`
}

// ReleaseSourceProbe 单个官方发布源的抓取诊断明细。
type ReleaseSourceProbe struct {
	Key        string `json:"key"`
	Label      string `json:"label"`
	URL        string `json:"url"`
	Status     string `json:"status"` // ok / failed / cached / empty
	HttpStatus int    `json:"httpStatus,omitempty"`
	DurationMs int64  `json:"durationMs"`
	ParsedInfo string `json:"parsedInfo,omitempty"`
	Error      string `json:"error,omitempty"`
}

// ReleaseFeedResult 官方发布源查询汇总。
type ReleaseFeedResult struct {
	Success      bool
	Facts        string
	SourceLabels string
	Cached       bool
	DurationMs   int64
	Probes       []ReleaseSourceProbe
}

type releaseSource struct {
	kind  string
	label string
	url   string
}

var knownSources = map[string][]releaseSource{
	"opencode": {
		{kind: "npm", label: "npm: opencode-ai", url: "https://registry.npmjs.org/opencode-ai/latest"},
		{kind: "github", label: "GitHub Releases: sst/opencode", url: "https://api.github.com/repos/sst/opencode/releases?per_page=5"},
	},
	"claudecode": {
		{kind: "npm", label: "npm: @anthropic-ai/claude-code", url: "https://registry.npmjs.org/@anthropic-ai/claude-code/latest"},
	},
	"codexcli": {
		{kind: "npm", label: "npm: @openai/codex", url: "https://registry.npmjs.org/@openai/codex/latest"},
		{kind: "github", label: "GitHub Releases: openai/codex", url: "https://api.github.com/repos/openai/codex/releases?per_page=5"},
	},
	"codexvscode": {
		{kind: "npm", label: "npm: @openai/codex", url: "https://registry.npmjs.org/@openai/codex/latest"},
		{kind: "github", label: "GitHub Releases: openai/codex", url: "https://api.github.com/repos/openai/codex/releases?per_page=5"},
	},
	"kimi": {
		{kind: "github", label: "GitHub Releases: MoonshotAI/kimi-cli", url: "https://api.github.com/repos/MoonshotAI/kimi-cli/releases?per_page=5"},
	},
	"zcode": {
		{kind: "changelog", label: "官方更新页: zcode.z.ai/changelog", url: "https://zcode.z.ai/en/changelog"},
	},
	"antigravity": {
		{kind: "antigravity-cli", label: "Antigravity CLI 官方更新日志", url: "https://antigravity.google/docs/changelog?tab=cli"},
	},
	"antigravitydesktop": {
		{kind: "antigravity-app", label: "Antigravity App/Desktop 官方更新日志", url: "https://antigravity.google/docs/changelog"},
	},
	"workbuddy": {
		{kind: "workbuddy-changelog", label: "官方更新页: workbuddy.cn/docs/workbuddy/Changelog", url: "https://www.workbuddy.cn/docs/workbuddy/Changelog"},
	},
	"workbuddyglobal": {
		{kind: "workbuddy-changelog", label: "官方更新页: workbuddy.ai/docs/workbuddy/Changelog", url: "https://www.workbuddy.ai/docs/workbuddy/Changelog"},
	},
}

// ReleaseFeedService 官方发布源探查服务（进程内 30 分钟缓存）。
type ReleaseFeedService struct {
	Client *http.Client
	Now    func() time.Time
	mu     sync.Mutex
	cache  map[string]cachedFeed
}

type cachedFeed struct {
	at  time.Time
	res ReleaseFeedResult
}

func NewReleaseFeedService(client *http.Client) *ReleaseFeedService {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &ReleaseFeedService{
		Client: client,
		cache:  make(map[string]cachedFeed),
	}
}

func (s *ReleaseFeedService) nowUTC() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *ReleaseFeedService) Lookup(ctx context.Context, profileKey string) ReleaseFeedResult {
	k := strings.ToLower(strings.TrimSpace(profileKey))
	now := s.nowUTC()
	s.mu.Lock()
	if c, ok := s.cache[k]; ok && now.Sub(c.at) < 30*time.Minute {
		cached := c.res
		s.mu.Unlock()
		cached.Cached = true
		cached.DurationMs = 0
		if len(cached.Probes) > 0 {
			probesCopy := make([]ReleaseSourceProbe, len(cached.Probes))
			for i, pr := range cached.Probes {
				pr.Status = "cached"
				pr.DurationMs = 0
				probesCopy[i] = pr
			}
			cached.Probes = probesCopy
		}
		return cached
	}
	s.mu.Unlock()

	sources, ok := knownSources[k]
	if !ok {
		return ReleaseFeedResult{Success: false}
	}

	totalStart := time.Now()
	type sourceResult struct {
		lines []string
		label string
		probe ReleaseSourceProbe
	}
	results := make([]sourceResult, len(sources))
	var wg sync.WaitGroup
	for i, src := range sources {
		wg.Add(1)
		go func(idx int, src releaseSource) {
			defer wg.Done()
			started := time.Now()
			probe := ReleaseSourceProbe{
				Key:   src.kind,
				Label: src.label,
				URL:   src.url,
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.url, nil)
			if err != nil {
				probe.Status = "failed"
				probe.DurationMs = time.Since(started).Milliseconds()
				probe.Error = "构造请求失败: " + err.Error()
				results[idx] = sourceResult{probe: probe}
				return
			}
			if src.kind == "github" {
				req.Header.Set("User-Agent", "AI-Tool-Admin")
				req.Header.Set("Accept", "application/vnd.github+json")
			} else {
				req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AI-Tool-Admin")
			}
			resp, err := s.Client.Do(req)
			if err != nil {
				probe.Status = "failed"
				probe.DurationMs = time.Since(started).Milliseconds()
				probe.Error = summarizeNetworkErr(err)
				results[idx] = sourceResult{probe: probe}
				return
			}
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
			_ = resp.Body.Close()
			probe.HttpStatus = resp.StatusCode
			probe.DurationMs = time.Since(started).Milliseconds()
			if readErr != nil {
				probe.Status = "failed"
				probe.Error = "读取响应失败: " + summarizeNetworkErr(readErr)
				results[idx] = sourceResult{probe: probe}
				return
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				probe.Status = "failed"
				probe.Error = httpStatusErrText(resp.StatusCode)
				results[idx] = sourceResult{probe: probe}
				return
			}
			lines := parseFeedLines(src.kind, string(body))
			if len(lines) == 0 {
				probe.Status = "empty"
				probe.Error = "页面可访问但未解析出版本摘要"
				results[idx] = sourceResult{probe: probe}
				return
			}
			probe.Status = "ok"
			probe.ParsedInfo = truncateRunes(strings.Join(lines, " | "), 180)
			results[idx] = sourceResult{lines: lines, label: src.label, probe: probe}
		}(i, src)
	}
	wg.Wait()

	var facts, labels []string
	probes := make([]ReleaseSourceProbe, 0, len(results))
	for _, r := range results {
		probes = append(probes, r.probe)
		if len(r.lines) > 0 {
			facts = append(facts, r.lines...)
			labels = append(labels, r.label)
		}
	}

	res := ReleaseFeedResult{
		Success:      len(facts) > 0,
		Facts:        strings.Join(facts, "\n"),
		SourceLabels: strings.Join(labels, "；"),
		DurationMs:   time.Since(totalStart).Milliseconds(),
		Probes:       probes,
	}
	if res.Success {
		s.mu.Lock()
		s.cache[k] = cachedFeed{at: now, res: res}
		s.mu.Unlock()
	}
	return res
}

func (s *ReleaseFeedService) LookupClaudeDesktop(ctx context.Context) []DesktopVersionSource {
	specs := []struct {
		key, label, url string
	}{
		{"cli", "Claude Code 官方更新日志", "https://code.claude.com/docs/en/changelog"},
		{"npm", "Claude Code npm latest", "https://registry.npmjs.org/@anthropic-ai/claude-code/latest"},
		{"desktop", "aiticker Desktop（第三方，平台需核实）", "https://aiticker.site/tools/claude-desktop/releases/"},
	}
	out := make([]DesktopVersionSource, len(specs))
	var wg sync.WaitGroup
	for i, sp := range specs {
		wg.Add(1)
		go func(idx int, key, label, target string) {
			defer wg.Done()
			started := time.Now()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
			if err != nil {
				msg := "来源查询失败: " + err.Error()
				out[idx] = DesktopVersionSource{Key: key, Label: label, URL: target, Error: &msg, DurationMs: time.Since(started).Milliseconds()}
				return
			}
			req.Header.Set("User-Agent", "Mozilla/5.0 AI-Tool-Admin")
			resp, err := s.Client.Do(req)
			if err != nil {
				msg := "来源查询失败: " + summarizeNetworkErr(err)
				out[idx] = DesktopVersionSource{Key: key, Label: label, URL: target, Error: &msg, DurationMs: time.Since(started).Milliseconds()}
				return
			}
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
			_ = resp.Body.Close()
			dur := time.Since(started).Milliseconds()
			if readErr != nil {
				msg := "来源读取失败: " + summarizeNetworkErr(readErr)
				out[idx] = DesktopVersionSource{Key: key, Label: label, URL: target, Error: &msg, HttpStatus: resp.StatusCode, DurationMs: dur}
				return
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				msg := "来源查询失败: " + httpStatusErrText(resp.StatusCode)
				out[idx] = DesktopVersionSource{Key: key, Label: label, URL: target, Error: &msg, HttpStatus: resp.StatusCode, DurationMs: dur}
				return
			}
			var ver string
			switch key {
			case "cli":
				ver = parseClaudeChangelogVersion(string(raw))
			case "npm":
				ver = parseNpmVersionOnly(string(raw))
			default:
				ver = parseClaudeDesktopVersion(string(raw))
			}
			if ver == "" {
				msg := "未能从来源识别版本"
				out[idx] = DesktopVersionSource{Key: key, Label: label, URL: target, Error: &msg, HttpStatus: resp.StatusCode, DurationMs: dur}
				return
			}
			out[idx] = DesktopVersionSource{Key: key, Label: label, URL: target, Version: &ver, HttpStatus: resp.StatusCode, DurationMs: dur}
		}(i, sp.key, sp.label, sp.url)
	}
	wg.Wait()
	return out
}

func summarizeNetworkErr(err error) string {
	if err == nil {
		return ""
	}
	if err == context.Canceled || strings.Contains(err.Error(), "context canceled") {
		return "请求已取消"
	}
	if err == context.DeadlineExceeded || strings.Contains(strings.ToLower(err.Error()), "timeout") || strings.Contains(strings.ToLower(err.Error()), "deadline exceeded") {
		return "请求超时（" + truncateRunes(err.Error(), 120) + "）"
	}
	return truncateRunes(err.Error(), 160)
}

func httpStatusErrText(code int) string {
	if code == http.StatusTooManyRequests {
		return "HTTP 429 触发上游频率限制"
	}
	if code == http.StatusForbidden {
		return "HTTP 403 访问被拒绝（可能触发风控或 API 限额）"
	}
	return "HTTP " + httpStatusInt(code)
}

func httpStatusInt(code int) string {
	if code <= 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	for code > 0 {
		i--
		buf[i] = byte('0' + code%10)
		code /= 10
	}
	return string(buf[i:])
}

var (
	reClaudeChangelog  = regexp.MustCompile(`(?i)<div\b[^>]*\bclass="[^"]*\bupdate-container\b[^"]*"[^>]*\bid="(\d+-\d+-\d+)"`)
	reClaudeDesktop    = regexp.MustCompile(`(?i)<ul\b[^>]*class="[^"]*\brel-list\b[^"]*"[^>]*>\s*<li>\s*<a\b[^>]*>\s*<code>v(\d+\.\d+\.\d+)</code>`)
	reAntigravityHub   = regexp.MustCompile(`(?is)<article\b[^>]*\sid=["']rel-hub-(\d+\.\d+\.\d+)["'][^>]*>(.*?)</article>`)
	reAntigravityCli   = regexp.MustCompile(`(?is)<article\b[^>]*\sid=["']rel-cli-(\d+\.\d+\.\d+)["'][^>]*>(.*?)</article>`)
	reHTMLTimeTag      = regexp.MustCompile(`(?i)<time\b[^>]*>([^<]+)</time>`)
	reScriptStyleBlock = regexp.MustCompile(`(?is)<(script|style|noscript|svg)\b[^>]*>.*?</(script|style|noscript|svg)>`)
	reMainOrArticle    = regexp.MustCompile(`(?is)<(main|article)\b[^>]*>(.*?)</(main|article)>`)
	reNavAsideBlock    = regexp.MustCompile(`(?is)<(nav|aside|header|footer)\b[^>]*>.*?</(nav|aside|header|footer)>`)
	reBlockEndTag      = regexp.MustCompile(`(?i)</(?:h[1-6]|p|li|div|section|article|tr)>|<br\s*/?>`)
	reSemverStrict     = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	reHTMLTags         = regexp.MustCompile(`<[^>]+>`)
	reWhitespace       = regexp.MustCompile(`\s+`)
)

func parseClaudeChangelogVersion(html string) string {
	m := reClaudeChangelog.FindStringSubmatch(html)
	if len(m) > 1 {
		return strings.ReplaceAll(m[1], "-", ".")
	}
	return ""
}

func parseClaudeDesktopVersion(html string) string {
	m := reClaudeDesktop.FindStringSubmatch(html)
	if len(m) > 1 {
		return m[1]
	}
	return ""
}

func parseNpmVersionOnly(raw string) string {
	var obj map[string]any
	if json.Unmarshal([]byte(raw), &obj) == nil {
		if v, ok := obj["version"].(string); ok && reSemverStrict.MatchString(v) {
			return v
		}
	}
	return ""
}

func extractAntigravityChangelogDigest(html string, desktop bool) string {
	clean := reScriptStyleBlock.ReplaceAllString(html, " ")
	re := reAntigravityCli
	productName := "Antigravity CLI"
	if desktop {
		re = reAntigravityHub
		productName = "Antigravity App"
	}
	m := re.FindStringSubmatch(clean)
	if len(m) < 3 {
		return ""
	}
	dateText := ""
	if dm := reHTMLTimeTag.FindStringSubmatch(m[2]); len(dm) > 1 {
		dateText = strings.TrimSpace(dm[1])
	}
	return "- " + productName + " 官方正式版：" + m[1] + "（" + dateText + "）"
}

func extractWorkBuddyChangelogDigest(html string) string {
	src := reScriptStyleBlock.ReplaceAllString(html, " ")
	if m := reMainOrArticle.FindStringSubmatch(src); len(m) >= 3 && strings.TrimSpace(m[2]) != "" {
		src = m[2]
	} else {
		src = reNavAsideBlock.ReplaceAllString(src, " ")
	}
	src = reBlockEndTag.ReplaceAllString(src, "\n")
	src = reHTMLTags.ReplaceAllString(src, " ")
	src = strings.NewReplacer(
		"&nbsp;", " ",
		"&amp;", "&",
		"&lt;", "<",
		"&gt;", ">",
		"&#x200B;", "",
		"&#8203;", "",
		"\u200b", "",
	).Replace(src)
	lines := strings.Split(src, "\n")
	var cleaned []string
	for _, ln := range lines {
		ln = reWhitespace.ReplaceAllString(strings.TrimSpace(ln), " ")
		if ln != "" {
			cleaned = append(cleaned, ln)
		}
	}
	text := strings.Join(cleaned, "\n")
	// 若仍残留顶部导航，定位到“WorkBuddy 更新日志”或“Changelog”标题开始截取。
	for _, anchor := range []string{"WorkBuddy 更新日志", "Changelog"} {
		if idx := strings.Index(text, anchor); idx > 0 && idx < 2000 {
			text = text[idx:]
			break
		}
	}
	return truncateRunes(strings.TrimSpace(text), 2500)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func parseFeedLines(kind, body string) []string {
	switch kind {
	case "npm":
		if v := parseNpmVersionOnly(body); v != "" {
			return []string{"- npm dist-tag latest：" + v + "（正式版）"}
		}
		return nil
	case "antigravity-app":
		if d := extractAntigravityChangelogDigest(body, true); d != "" {
			return []string{d}
		}
		return nil
	case "antigravity-cli":
		if d := extractAntigravityChangelogDigest(body, false); d != "" {
			return []string{d}
		}
		return nil
	case "workbuddy-changelog":
		if d := extractWorkBuddyChangelogDigest(body); d != "" {
			return []string{d}
		}
		return nil
	case "github":
		var items []map[string]any
		if json.Unmarshal([]byte(body), &items) != nil {
			return nil
		}
		var out []string
		for _, it := range items {
			tag, _ := it["tag_name"].(string)
			pre, _ := it["prerelease"].(bool)
			pub, _ := it["published_at"].(string)
			if tag != "" {
				out = append(out, "release tag="+tag+" prerelease="+boolWord(pre)+" published_at="+pub)
			}
		}
		return out
	default:
		text := reScriptStyleBlock.ReplaceAllString(body, " ")
		text = reHTMLTags.ReplaceAllString(text, " ")
		text = reWhitespace.ReplaceAllString(strings.TrimSpace(text), " ")
		text = truncateRunes(text, 3000)
		if text == "" {
			return nil
		}
		return []string{text}
	}
}

func boolWord(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
