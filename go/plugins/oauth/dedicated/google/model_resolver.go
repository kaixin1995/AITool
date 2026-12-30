package google

// Google / Antigravity 模型名称解析器：
// 将桌面端遥测/日志上报的展示名（如 "Gemini Neon (High)"、"Gemini Neon (XHigh)"、
// "Orchestrator (Neon)"）或内部占位符（如 "MODEL_PLACEHOLDER_M532"）自动映射为真实上游模型 slug
// （如 "gemini-4-neon-high"、"gemini-4-neon-xhigh"、"gemini-pro-orchestrator-neon"）。
//
// 映射数据完全动态来源于库内已有 GoogleAccounts.LastQuotaRawJson（fetchAvailableModels 快照）
// 与 ModelLibraryItems / SiteModelMappings，不依赖会过时的静态硬编码清单。

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"strings"
	"unicode"
)

// ModelAliasResolver 账号/全局级 Antigravity 模型展示名与占位符解析器。
type ModelAliasResolver struct {
	slugByLower        map[string]string
	placeholderToSlug  map[string]string
	displayCandidates  map[string][]string
	librarySlugs       map[string]bool
	allSlugs           []string
	accountDisplayMap  map[string]map[string][]string // lower(accountId) -> lower(displayName) -> []slug
	accountPlaceholder map[string]map[string]string   // lower(accountId) -> lower(placeholder) -> slug
	siteMappedSlugs    map[string]map[string]bool     // lower(siteId) -> lower(slug) -> true
}

// BuildModelAliasResolver 从数据库加载 GoogleAccounts.LastQuotaRawJson、ModelLibraryItems、SiteModelMappings 构建解析器。
func BuildModelAliasResolver(ctx context.Context, reader *sql.DB) (*ModelAliasResolver, error) {
	r := &ModelAliasResolver{
		slugByLower:        map[string]string{},
		placeholderToSlug:  map[string]string{},
		displayCandidates:  map[string][]string{},
		librarySlugs:       map[string]bool{},
		accountDisplayMap:  map[string]map[string][]string{},
		accountPlaceholder: map[string]map[string]string{},
		siteMappedSlugs:    map[string]map[string]bool{},
	}
	if reader == nil {
		return r, nil
	}

	// 1. ModelLibraryItems（已入库权威 slug 与展示名）
	if rows, err := reader.QueryContext(ctx, `SELECT ModelName, DisplayName FROM ModelLibraryItems`); err == nil {
		for rows.Next() {
			var modelName, displayName sql.NullString
			if rows.Scan(&modelName, &displayName) != nil {
				continue
			}
			slug := strings.TrimSpace(modelName.String)
			if slug == "" {
				continue
			}
			r.addSlug(slug)
			r.librarySlugs[strings.ToLower(slug)] = true
			if dn := normalizeDisplayKey(displayName.String); dn != "" && dn != normalizeDisplayKey(slug) {
				r.displayCandidates[dn] = appendUniqueStr(r.displayCandidates[dn], slug)
			}
		}
		_ = rows.Close()
	}

	// 2. SiteModelMappings（已映射站点模型，作为多候选时的优选依据）
	if rows, err := reader.QueryContext(ctx, `SELECT SiteId, RemoteModelName FROM SiteModelMappings WHERE IsEnabled=1`); err == nil {
		for rows.Next() {
			var siteID, remote sql.NullString
			if rows.Scan(&siteID, &remote) != nil {
				continue
			}
			sid := strings.ToLower(strings.TrimSpace(siteID.String))
			slug := strings.TrimSpace(remote.String)
			if sid == "" || slug == "" {
				continue
			}
			r.addSlug(slug)
			if r.siteMappedSlugs[sid] == nil {
				r.siteMappedSlugs[sid] = map[string]bool{}
			}
			r.siteMappedSlugs[sid][strings.ToLower(slug)] = true
		}
		_ = rows.Close()
	}

	// 3. GoogleAccounts.LastQuotaRawJson（fetchAvailableModels 真实返回的 slug -> displayName / model placeholder）
	rows, err := reader.QueryContext(ctx, `SELECT Id, LastQuotaRawJson FROM GoogleAccounts WHERE LastQuotaRawJson IS NOT NULL AND trim(LastQuotaRawJson)<>''`)
	if err != nil {
		return r, err
	}
	defer rows.Close()
	for rows.Next() {
		var acctID, rawJSON sql.NullString
		if rows.Scan(&acctID, &rawJSON) != nil || !rawJSON.Valid {
			continue
		}
		r.ingestQuotaModelsJSON(strings.ToLower(strings.TrimSpace(acctID.String)), rawJSON.String)
	}
	return r, rows.Err()
}

// ingestQuotaModelsJSON 解析 LastQuotaRawJson 中的 models 字典，建立 slug / displayName / model 占位符索引。
func (r *ModelAliasResolver) ingestQuotaModelsJSON(acctKey, rawJSON string) {
	var doc struct {
		Models map[string]struct {
			DisplayName string `json:"displayName"`
			Model       string `json:"model"`
		} `json:"models"`
	}
	if json.Unmarshal([]byte(rawJSON), &doc) != nil || len(doc.Models) == 0 {
		return
	}
	slugs := make([]string, 0, len(doc.Models))
	for slug := range doc.Models {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)

	for _, slug := range slugs {
		meta := doc.Models[slug]
		trimmedSlug := strings.TrimSpace(slug)
		if trimmedSlug == "" {
			continue
		}
		r.addSlug(trimmedSlug)
		if ph := strings.ToLower(strings.TrimSpace(meta.Model)); ph != "" {
			if _, exists := r.placeholderToSlug[ph]; !exists {
				r.placeholderToSlug[ph] = trimmedSlug
			}
			if acctKey != "" {
				if r.accountPlaceholder[acctKey] == nil {
					r.accountPlaceholder[acctKey] = map[string]string{}
				}
				r.accountPlaceholder[acctKey][ph] = trimmedSlug
			}
		}
		if dn := normalizeDisplayKey(meta.DisplayName); dn != "" {
			r.displayCandidates[dn] = appendUniqueStr(r.displayCandidates[dn], trimmedSlug)
			if acctKey != "" {
				if r.accountDisplayMap[acctKey] == nil {
					r.accountDisplayMap[acctKey] = map[string][]string{}
				}
				r.accountDisplayMap[acctKey][dn] = appendUniqueStr(r.accountDisplayMap[acctKey][dn], trimmedSlug)
			}
		}
	}
}

func (r *ModelAliasResolver) addSlug(slug string) {
	low := strings.ToLower(slug)
	if _, exists := r.slugByLower[low]; !exists {
		r.slugByLower[low] = slug
		r.allSlugs = append(r.allSlugs, slug)
	}
}

// Resolve 将上报的模型名（可能是 slug、UI 展示名或 MODEL_PLACEHOLDER_*）解析为规范上游 slug。
// matched=true 表示成功匹配到已知真实模型 slug；未命中时原样返回去空白后的输入。
func (r *ModelAliasResolver) Resolve(accountID, siteID, rawModel string) (slug string, matched bool) {
	trimmed := strings.TrimSpace(rawModel)
	if trimmed == "" {
		return "antigravity", false
	}
	if r == nil {
		return trimmed, false
	}
	low := strings.ToLower(trimmed)
	acctKey := strings.ToLower(strings.TrimSpace(accountID))
	siteKey := strings.ToLower(strings.TrimSpace(siteID))

	// 1. 精确 slug 命中
	if canonical, ok := r.slugByLower[low]; ok {
		return canonical, true
	}

	// 2. MODEL_PLACEHOLDER_* 内部代号命中（优先本账号快照）
	if acctKey != "" {
		if canonical, ok := r.accountPlaceholder[acctKey][low]; ok {
			return canonical, true
		}
	}
	if canonical, ok := r.placeholderToSlug[low]; ok {
		return canonical, true
	}

	// 3. UI 展示名精确命中（忽略大小写与空白/括号差异；优先本账号快照）
	dnKey := normalizeDisplayKey(trimmed)
	if dnKey != "" {
		if acctKey != "" {
			if cands := r.accountDisplayMap[acctKey][dnKey]; len(cands) > 0 {
				return r.pickBestCandidate(dnKey, siteKey, cands), true
			}
		}
		if cands := r.displayCandidates[dnKey]; len(cands) > 0 {
			return r.pickBestCandidate(dnKey, siteKey, cands), true
		}
	}

	// 4. 词元有序子序列回退（如未拉过 fetchAvailableModels，仍能把 "Gemini Neon (High)" 匹配到模型库已有的 "gemini-4-neon-high"）
	inTokens := splitNormalizedTokens(trimmed)
	if len(inTokens) >= 2 {
		var fuzzy []string
		for _, cand := range r.allSlugs {
			if tokensMatchInOrder(inTokens, splitNormalizedTokens(cand)) {
				fuzzy = append(fuzzy, cand)
			}
		}
		if len(fuzzy) > 0 {
			return r.pickBestCandidate(dnKey, siteKey, fuzzy), true
		}
	}

	return trimmed, false
}

// pickBestCandidate 多个 slug 共用同一 displayName 时的确定性择优规则：
//  1. 词元完全一致优先（如 "Gemini 3.5 Flash Lite" → "gemini-3.5-flash-lite" 优于 "gemini-2.5-flash"）；
//  2. 非 -tiered- 规范 slug 优先于内部 -tiered- 变体（如 "gemini-4-hydrogen-high" 优于 "gemini-4-hydrogen-tiered-high"）；
//  3. 已在目标站点映射启用 > 已在 ModelLibraryItems 建档；
//  4. 较短 slug 优先，最后按字典序确定性收敛。
func (r *ModelAliasResolver) pickBestCandidate(dnKey, siteKey string, cands []string) string {
	if len(cands) == 1 {
		return cands[0]
	}
	dnTokens := splitNormalizedTokens(dnKey)
	siteMap := r.siteMappedSlugs[siteKey]

	best := cands[0]
	bestScore := r.scoreCandidate(best, dnTokens, siteMap)
	for _, c := range cands[1:] {
		sc := r.scoreCandidate(c, dnTokens, siteMap)
		if sc > bestScore || (sc == bestScore && (len(c) < len(best) || (len(c) == len(best) && c < best))) {
			best = c
			bestScore = sc
		}
	}
	return best
}

func (r *ModelAliasResolver) scoreCandidate(slug string, dnTokens []string, siteMap map[string]bool) int {
	score := 0
	low := strings.ToLower(slug)
	slugTokens := splitNormalizedTokens(slug)

	if equalTokens(dnTokens, slugTokens) {
		score += 1000
	} else if tokensMatchInOrder(dnTokens, slugTokens) {
		score += 300
	}
	if !strings.Contains(low, "-tiered-") && !strings.HasSuffix(low, "-tiered") {
		score += 200
	}
	if !strings.HasPrefix(low, "tab_") {
		score += 100
	}
	if siteMap != nil && siteMap[low] {
		score += 50
	}
	if r.librarySlugs[low] {
		score += 25
	}
	return score
}

func normalizeDisplayKey(raw string) string {
	tokens := splitNormalizedTokens(raw)
	if len(tokens) == 0 {
		return ""
	}
	return strings.Join(tokens, " ")
}

func splitNormalizedTokens(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, ch := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsLetter(ch) || unicode.IsDigit(ch) || ch == '.' {
			cur.WriteRune(ch)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func equalTokens(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func tokensMatchInOrder(needle, haystack []string) bool {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return false
	}
	j := 0
	for _, h := range haystack {
		if h == needle[j] {
			j++
			if j == len(needle) {
				return true
			}
		}
	}
	return false
}

func appendUniqueStr(slice []string, item string) []string {
	for _, s := range slice {
		if strings.EqualFold(s, item) {
			return slice
		}
	}
	return append(slice, item)
}
