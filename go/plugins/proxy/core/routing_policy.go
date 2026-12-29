package proxycore

// G3.2 可插拔路由候选策略：
//   - SessionAffinity（会话亲和：5 分钟 TTL、上限 512、O(n) 最久未用淘汰）
//   - RouteQuotaOrdering（配额感知排序：60s 批量缓存、按最早未来重置优先、尊重 FallbackGroupId 边界）
//   - TieredRouteCooldown（分级冷却：402/429 配额休到重置点封顶 8 天、429 限流封顶 1 小时、其余走熔断）
//   - StrictClientErrorFallback（400/413/422 严谨词表判定）
//   - AttemptTracker（FallbackGroup 感知候选推进）

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
)

const (
	affinityMaxEntries   = 512
	affinityEntryTTL     = 5 * time.Minute
	quotaResetCacheTTL   = 60 * time.Second
	maxQuotaRestDuration = 8 * 24 * time.Hour
	minQuotaRestDuration = time.Minute
	maxRateLimitRest     = time.Hour
	defaultOverloadRest  = 15 * time.Second
	maxOverloadRest      = 30 * time.Second
)

type affinityEntry struct {
	key        metadata.CircuitKey
	lastUsedAt time.Time
}

// SessionAffinity 5 分钟会话亲和粘性（避免每请求回退打散上游 prompt cache）。
type SessionAffinity struct {
	mu         sync.Mutex
	entries    map[string]affinityEntry
	lastPruned time.Time
	Now        func() time.Time
}

// NewSessionAffinity 创建会话亲和表。
func NewSessionAffinity() *SessionAffinity {
	return &SessionAffinity{
		entries:    map[string]affinityEntry{},
		lastPruned: time.Now().UTC(),
		Now:        func() time.Time { return time.Now().UTC() },
	}
}

func (a *SessionAffinity) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now().UTC()
}

// TryResolveConversationKey 解析会话指纹：请求头优先，否则 SHA256(model + "\n" + firstUserMsg[:512])。
func TryResolveConversationKey(r *http.Request, modelName string, body []byte) string {
	if r != nil {
		for _, hdr := range []string{"X-Session-Id", "X-Conversation-Id", "Session-Id", "Thread-Id"} {
			if v := strings.TrimSpace(r.Header.Get(hdr)); v != "" {
				return "h:" + v
			}
		}
	}
	firstUser := extractFirstUserMessage(body)
	if strings.TrimSpace(firstUser) == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(modelName + "\n" + firstUser))
	return "m:" + strings.ToUpper(hex.EncodeToString(sum[:]))
}

// extractFirstUserMessage 流式扫描 JSON 顶层字段，找到首条 user 消息即早停返回（不设 2MB 硬截断、避免整包反序列化）。
// 彻底防止长对话请求体突破 2MB 后会话指纹丢失、Session-Id / prompt_cache_key 随机漂移导致上游缓存归零。
func extractFirstUserMessage(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return ""
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return ""
	}

	var promptCandidate string
	for dec.More() {
		keyTok, kerr := dec.Token()
		if kerr != nil {
			break
		}
		key, ok := keyTok.(string)
		if !ok {
			break
		}
		switch key {
		case "messages":
			if txt := scanFirstUserFromArray(dec, false); txt != "" {
				return txt
			}
		case "input":
			if txt := scanFirstUserFromInput(dec); txt != "" {
				return txt
			}
		case "prompt":
			if txt := readStringOrSkip(dec); txt != "" && promptCandidate == "" {
				promptCandidate = trunc512(txt)
			}
		default:
			if serr := skipJSONValue(dec); serr != nil {
				return promptCandidate
			}
		}
	}
	return promptCandidate
}

type streamUserMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
	Text    string `json:"text"`
}

func scanFirstUserFromArray(dec *json.Decoder, allowEmptyRole bool) string {
	tok, err := dec.Token()
	if err != nil {
		return ""
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return ""
	}
	if delim == '{' {
		_ = skipRemainingContainer(dec, '}')
		return ""
	}
	if delim != '[' {
		return ""
	}
	for dec.More() {
		var item streamUserMessage
		if derr := dec.Decode(&item); derr != nil {
			return ""
		}
		if allowEmptyRole {
			if item.Role != "" && !strings.EqualFold(item.Role, "user") {
				continue
			}
		} else if !strings.EqualFold(item.Role, "user") {
			continue
		}
		if txt := readMessageText(item.Content); txt != "" {
			return trunc512(txt)
		}
		if allowEmptyRole && strings.TrimSpace(item.Text) != "" {
			return trunc512(item.Text)
		}
	}
	_, _ = dec.Token() // consume ']'
	return ""
}

func scanFirstUserFromInput(dec *json.Decoder) string {
	tok, err := dec.Token()
	if err != nil {
		return ""
	}
	switch v := tok.(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			return trunc512(v)
		}
		return ""
	case json.Delim:
		if v == '[' {
			for dec.More() {
				var item streamUserMessage
				if derr := dec.Decode(&item); derr != nil {
					return ""
				}
				if item.Role != "" && !strings.EqualFold(item.Role, "user") {
					continue
				}
				if txt := readMessageText(item.Content); txt != "" {
					return trunc512(txt)
				}
				if strings.TrimSpace(item.Text) != "" {
					return trunc512(item.Text)
				}
			}
			_, _ = dec.Token() // consume ']'
			return ""
		}
		if v == '{' {
			_ = skipRemainingContainer(dec, '}')
		}
	}
	return ""
}

func readStringOrSkip(dec *json.Decoder) string {
	tok, err := dec.Token()
	if err != nil {
		return ""
	}
	switch v := tok.(type) {
	case string:
		return strings.TrimSpace(v)
	case json.Delim:
		if v == '{' {
			_ = skipRemainingContainer(dec, '}')
		} else if v == '[' {
			_ = skipRemainingContainer(dec, ']')
		}
	}
	return ""
}

func skipJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if delim, ok := tok.(json.Delim); ok {
		if delim == '{' {
			return skipRemainingContainer(dec, '}')
		}
		if delim == '[' {
			return skipRemainingContainer(dec, ']')
		}
	}
	return nil
}

func skipRemainingContainer(dec *json.Decoder, closing json.Delim) error {
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			if err == io.EOF {
				return err
			}
			return err
		}
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 && delim != closing {
					return nil
				}
			}
		}
	}
	return nil
}

func readMessageText(c any) string {
	switch v := c.(type) {
	case string:
		return strings.TrimSpace(v)
	case []any:
		var b strings.Builder
		for _, p := range v {
			pm, _ := p.(map[string]any)
			if pm == nil {
				continue
			}
			if t, ok := pm["text"].(string); ok && t != "" {
				b.WriteString(t)
			}
		}
		return strings.TrimSpace(b.String())
	}
	return ""
}

func trunc512(s string) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) > 512 {
		return string(runes[:512])
	}
	return s
}

// PurgeExpired 主动清理过期会话亲和条目（供空闲内存回收钩子调用）。
func (a *SessionAffinity) PurgeExpired() {
	if a == nil {
		return
	}
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastPruned = now
	for k, v := range a.entries {
		if now.Sub(v.lastUsedAt) > affinityEntryTTL {
			delete(a.entries, k)
		}
	}
}

// TryOrderForConversation 把亲和命中的候选挪到切片首部。
func (a *SessionAffinity) TryOrderForConversation(routes []*metadata.RouteTarget, conversationKey string) bool {
	if a == nil || strings.TrimSpace(conversationKey) == "" || len(routes) == 0 {
		return false
	}
	now := a.now()
	a.mu.Lock()
	entry, ok := a.entries[conversationKey]
	if !ok {
		a.mu.Unlock()
		return false
	}
	if now.Sub(entry.lastUsedAt) > affinityEntryTTL {
		delete(a.entries, conversationKey)
		a.mu.Unlock()
		return false
	}
	a.mu.Unlock()

	idx := -1
	for i, r := range routes {
		if r.CircuitKey == entry.key {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	if idx == 0 {
		return true
	}
	pinned := routes[idx]
	copy(routes[1:idx+1], routes[0:idx])
	routes[0] = pinned
	return true
}

// RecordSuccess 记录本次成功应答的候选，维持 <=512 条并按最久未用淘汰。
func (a *SessionAffinity) RecordSuccess(conversationKey string, circuitKey metadata.CircuitKey) {
	if a == nil || strings.TrimSpace(conversationKey) == "" {
		return
	}
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if now.Sub(a.lastPruned) >= time.Hour {
		a.lastPruned = now
		for k, v := range a.entries {
			if now.Sub(v.lastUsedAt) > affinityEntryTTL {
				delete(a.entries, k)
			}
		}
	}
	for len(a.entries) >= affinityMaxEntries {
		var oldestKey string
		var oldestAt time.Time
		first := true
		for k, v := range a.entries {
			if first || v.lastUsedAt.Before(oldestAt) {
				oldestKey = k
				oldestAt = v.lastUsedAt
				first = false
			}
		}
		if oldestKey == "" {
			break
		}
		delete(a.entries, oldestKey)
	}
	a.entries[conversationKey] = affinityEntry{key: circuitKey, lastUsedAt: now}
}

type quotaResetCacheEntry struct {
	fetchedAt     time.Time
	earliestReset *time.Time
}

// CandidatePolicy 候选排序 + 分级冷却 + 严格回退策略集合。
type CandidatePolicy struct {
	Reader   *sql.DB
	Circuits *CircuitStore
	Affinity *SessionAffinity
	Now      func() time.Time

	mu         sync.Mutex
	resetCache map[string]quotaResetCacheEntry // siteKeyId or siteId -> entry
}

// NewCandidatePolicy 构造候选策略服务。
func NewCandidatePolicy(reader *sql.DB, circuits *CircuitStore, affinity *SessionAffinity) *CandidatePolicy {
	if affinity == nil {
		affinity = NewSessionAffinity()
	}
	return &CandidatePolicy{
		Reader:     reader,
		Circuits:   circuits,
		Affinity:   affinity,
		Now:        func() time.Time { return time.Now().UTC() },
		resetCache: map[string]quotaResetCacheEntry{},
	}
}

func (p *CandidatePolicy) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now().UTC()
}

// OnAccountQuotaRecovered 配额恢复时释放站点级配额休息与缓存。
func (p *CandidatePolicy) OnAccountQuotaRecovered(token QuotaRestReleaseToken) {
	p.mu.Lock()
	delete(p.resetCache, strings.ToLower(token.SiteID))
	p.mu.Unlock()
	if p.Circuits != nil {
		p.Circuits.ClearQuotaRest(token)
	}
}

// PreorderCandidates 候选预排序（保持 FallbackGroupId 分组边界；会话亲和优先于配额重置排序）。
func (p *CandidatePolicy) PreorderCandidates(ctx context.Context, routes []*metadata.RouteTarget, quotaOrderingEnabled bool, scopedConversationKey string) []*metadata.RouteTarget {
	if len(routes) == 0 {
		return nil
	}
	hasGroups := false
	for _, r := range routes {
		if r.FallbackGroupId != "" {
			hasGroups = true
			break
		}
	}
	if !hasGroups {
		if scopedConversationKey == "" && !quotaOrderingEnabled {
			out := make([]*metadata.RouteTarget, len(routes))
			copy(out, routes)
			return out
		}
		list := make([]*metadata.RouteTarget, len(routes))
		copy(list, routes)
		if scopedConversationKey != "" && p.Affinity.TryOrderForConversation(list, scopedConversationKey) {
			return list
		}
		if !quotaOrderingEnabled || len(list) < 2 {
			return list
		}
		resets := p.loadResetsBatch(ctx, list)
		sortByEarliestReset(list, resets)
		return list
	}

	var resets map[*metadata.RouteTarget]*time.Time
	if quotaOrderingEnabled {
		resets = p.loadResetsBatch(ctx, routes)
	}
	type grp struct {
		id       string
		minOrder int
		members  []*metadata.RouteTarget
	}
	order := []string{}
	byGroup := map[string]*grp{}
	for _, r := range routes {
		gid := r.FallbackGroupId
		g, ok := byGroup[gid]
		if !ok {
			g = &grp{id: gid, minOrder: r.FallbackGroupOrder}
			byGroup[gid] = g
			order = append(order, gid)
		}
		if r.FallbackGroupOrder < g.minOrder {
			g.minOrder = r.FallbackGroupOrder
		}
		g.members = append(g.members, r)
	}
	groups := make([]*grp, 0, len(order))
	for _, gid := range order {
		groups = append(groups, byGroup[gid])
	}
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].minOrder < groups[j].minOrder })

	out := make([]*metadata.RouteTarget, 0, len(routes))
	for _, g := range groups {
		members := make([]*metadata.RouteTarget, len(g.members))
		copy(members, g.members)
		if scopedConversationKey != "" && p.Affinity.TryOrderForConversation(members, scopedConversationKey) {
			out = append(out, members...)
			continue
		}
		if quotaOrderingEnabled && len(members) > 1 {
			sortByEarliestReset(members, resets)
		}
		out = append(out, members...)
	}
	return out
}

func sortByEarliestReset(list []*metadata.RouteTarget, resets map[*metadata.RouteTarget]*time.Time) {
	type indexed struct {
		r   *metadata.RouteTarget
		t   *time.Time
		idx int
	}
	items := make([]indexed, len(list))
	for i, r := range list {
		items[i] = indexed{r: r, t: resets[r], idx: i}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].r.ModelPriority != items[j].r.ModelPriority {
			return items[i].r.ModelPriority < items[j].r.ModelPriority
		}
		hi, hj := items[i].t != nil, items[j].t != nil
		if hi != hj {
			return hi
		}
		if hi && hj && !items[i].t.Equal(*items[j].t) {
			return items[i].t.Before(*items[j].t)
		}
		return items[i].idx < items[j].idx
	})
	for i := range items {
		list[i] = items[i].r
	}
}

func (p *CandidatePolicy) loadResetsBatch(ctx context.Context, routes []*metadata.RouteTarget) map[*metadata.RouteTarget]*time.Time {
	out := make(map[*metadata.RouteTarget]*time.Time, len(routes))
	if p.Reader == nil || len(routes) == 0 {
		return out
	}
	now := p.now()
	var misses []*metadata.RouteTarget
	p.mu.Lock()
	for _, r := range routes {
		key := strings.ToLower(r.SiteKeyId)
		if key == "" {
			key = strings.ToLower(r.SiteId)
		}
		if entry, ok := p.resetCache[key]; ok && now.Sub(entry.fetchedAt) < quotaResetCacheTTL {
			out[r] = entry.earliestReset
		} else {
			misses = append(misses, r)
		}
	}
	p.mu.Unlock()
	if len(misses) == 0 {
		return out
	}

	// 批量查询 SiteKeys 与 OAuth 账号最早重置时间
	keyResets := map[string]*time.Time{}
	siteResets := map[string]*time.Time{}
	p.queryKeyResetMap(ctx, misses, keyResets, siteResets)
	oauthResets := p.queryOAuthResetMap(ctx, misses, now)

	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range misses {
		var earliest *time.Time
		if r.SiteKeyId != "" {
			earliest = keyResets[strings.ToLower(r.SiteKeyId)]
		} else if t, ok := siteResets[strings.ToLower(r.SiteId)]; ok {
			earliest = t
		} else if r.AccountIdentity != nil {
			earliest = oauthResets[r.SiteId]
		}
		key := strings.ToLower(r.SiteKeyId)
		if key == "" {
			key = strings.ToLower(r.SiteId)
		}
		p.resetCache[key] = quotaResetCacheEntry{fetchedAt: now, earliestReset: earliest}
		out[r] = earliest
	}
	return out
}

func (p *CandidatePolicy) queryKeyResetMap(ctx context.Context, misses []*metadata.RouteTarget, byKey, bySite map[string]*time.Time) {
	keyIDs := map[string]struct{}{}
	siteIDs := map[string]struct{}{}
	for _, r := range misses {
		if r.SiteKeyId != "" {
			keyIDs[strings.ToLower(r.SiteKeyId)] = struct{}{}
		} else if r.SiteId != "" {
			siteIDs[strings.ToLower(r.SiteId)] = struct{}{}
		}
	}
	if len(keyIDs) > 0 {
		ph, args := sqlInSet(keyIDs)
		rows, err := p.Reader.QueryContext(ctx, `SELECT Id, SiteId, LastQuotaRawJson FROM SiteKeys WHERE LOWER(Id) IN (`+ph+`)`, args...)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var id, siteID string
				var raw sql.NullString
				if rows.Scan(&id, &siteID, &raw) == nil && raw.Valid {
					if t := extractEarliestFutureResetFromJSON(raw.String, p.now()); t != nil {
						k := strings.ToLower(id)
						byKey[k] = minTimePtr(byKey[k], t)
					}
				}
			}
		}
	}
	if len(siteIDs) > 0 {
		ph, args := sqlInSet(siteIDs)
		rows, err := p.Reader.QueryContext(ctx, `SELECT SiteId, LastQuotaRawJson FROM SiteKeys WHERE LOWER(SiteId) IN (`+ph+`) AND IsEnabled=1`, args...)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var siteID string
				var raw sql.NullString
				if rows.Scan(&siteID, &raw) == nil && raw.Valid {
					if t := extractEarliestFutureResetFromJSON(raw.String, p.now()); t != nil {
						s := strings.ToLower(siteID)
						bySite[s] = minTimePtr(bySite[s], t)
					}
				}
			}
		}
	}
}

func (p *CandidatePolicy) queryOAuthResetMap(ctx context.Context, misses []*metadata.RouteTarget, now time.Time) map[string]*time.Time {
	out := map[string]*time.Time{}
	siteIDs := map[string]struct{}{}
	canonicalSiteID := map[string]string{}
	for _, r := range misses {
		if r.SiteId != "" {
			low := strings.ToLower(r.SiteId)
			siteIDs[low] = struct{}{}
			canonicalSiteID[low] = r.SiteId
		}
	}
	if len(siteIDs) == 0 {
		return out
	}
	ph, args := sqlInSet(siteIDs)
	for _, spec := range []struct {
		table      string
		softDelete bool
	}{
		{"CodexAccounts", false},
		{"GoogleAccounts", false},
		{"KimiAccounts", true},
		{"XaiAccounts", true},
		{"DeviceOAuthAccounts", true},
	} {
		q := `SELECT LinkedSiteId, LastQuotaRawJson FROM ` + spec.table + ` WHERE LOWER(LinkedSiteId) IN (` + ph + `)`
		if spec.softDelete {
			q += ` AND IsDeleted=0`
		}
		if rows, err := p.Reader.QueryContext(ctx, q, args...); err == nil {
			for rows.Next() {
				var sid string
				var raw sql.NullString
				if rows.Scan(&sid, &raw) == nil && raw.Valid {
					if t := extractEarliestFutureResetFromJSON(raw.String, now); t != nil {
						key := canonicalSiteID[strings.ToLower(sid)]
						if key == "" {
							key = sid
						}
						out[key] = minTimePtr(out[key], t)
					}
				}
			}
			_ = rows.Close()
		}
	}
	return out
}

// extractEarliestFutureResetFromJSON 从任意缓存配额 JSON 中提取未来最早的 resetAt / reset_at / resets_at。
func extractEarliestFutureResetFromJSON(raw string, now time.Time) *time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "{") && !strings.HasPrefix(raw, "[") {
		return nil
	}
	var doc any
	if json.Unmarshal([]byte(raw), &doc) != nil {
		return nil
	}
	var best *time.Time
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				lk := strings.ToLower(k)
				if lk == "resetat" || lk == "reset_at" || lk == "resets_at" || lk == "resettime" || lk == "reset_at_utc" || lk == "resetatutc" {
					switch tv := val.(type) {
					case string:
						if parsed, err := domain.ParseDbTime(tv); err == nil && parsed.Time.After(now) {
							t := parsed.Time.UTC()
							best = minTimePtr(best, &t)
						}
					case float64:
						if tv > 1_600_000_000 {
							t := time.Unix(int64(tv), 0).UTC()
							if t.After(now) {
								best = minTimePtr(best, &t)
							}
						}
					}
				}
				walk(val)
			}
		case []any:
			for _, item := range x {
				walk(item)
			}
		}
	}
	walk(doc)
	return best
}

func minTimePtr(a, b *time.Time) *time.Time {
	if b == nil {
		return a
	}
	if a == nil || b.Before(*a) {
		return b
	}
	return a
}

func sqlInSet(set map[string]struct{}) (string, []any) {
	ph := make([]string, 0, len(set))
	args := make([]any, 0, len(set))
	for k := range set {
		ph = append(ph, "?")
		args = append(args, k)
	}
	return strings.Join(ph, ","), args
}

// RecordFailure 根据状态码、错误体与分级冷却开关决定 Rest 或 Block（对齐 .NET RecordRouteFailureAsync）。
func (p *CandidatePolicy) RecordFailure(ctx context.Context, route *metadata.RouteTarget, statusCode int, errorBody string, retryAfterSec int, tieredCooldown bool) {
	if p == nil || p.Circuits == nil || route == nil {
		return
	}
	meta := &CircuitRouteMeta{
		SiteId:        route.SiteId,
		SiteName:      route.SiteName,
		SiteModel:     route.SiteModelName,
		UpstreamModel: route.UpstreamModelName,
	}
	if !tieredCooldown {
		p.Circuits.Block(route.CircuitKey, meta)
		return
	}
	if statusCode == http.StatusPaymentRequired || (statusCode == http.StatusTooManyRequests && LooksLikeQuotaExhaustion(errorBody)) {
		now := p.now()
		resets := p.loadResetsBatch(ctx, []*metadata.RouteTarget{route})
		until := now.Add(30 * time.Minute)
		if r := resets[route]; r != nil && r.After(now) {
			until = *r
		}
		if until.Before(now.Add(minQuotaRestDuration)) {
			until = now.Add(minQuotaRestDuration)
		}
		if until.After(now.Add(maxQuotaRestDuration)) {
			until = now.Add(maxQuotaRestDuration)
		}
		p.Circuits.Rest(route.CircuitKey, until, fmt.Sprintf("配额耗尽，休息至 %s", until.Local().Format("01-02 15:04")), meta, RestQuota, route.SiteId)
		return
	}
	if statusCode == http.StatusTooManyRequests {
		secs := retryAfterSec
		if secs <= 0 {
			secs = 120
		}
		if secs > int(maxRateLimitRest.Seconds()) {
			secs = int(maxRateLimitRest.Seconds())
		}
		rest := time.Duration(secs) * time.Second
		p.Circuits.Rest(route.CircuitKey, p.now().Add(rest), fmt.Sprintf("限流，休息 %d 分钟", int(rest.Minutes()+0.5)), meta, RestLimit, route.SiteId)
		return
	}
	if (statusCode == http.StatusServiceUnavailable || statusCode == 529) && LooksLikeServerOverloaded(errorBody) {
		secs := retryAfterSec
		if secs <= 0 {
			secs = int(defaultOverloadRest.Seconds())
		}
		if secs > int(maxOverloadRest.Seconds()) {
			secs = int(maxOverloadRest.Seconds())
		}
		rest := time.Duration(secs) * time.Second
		p.Circuits.Rest(route.CircuitKey, p.now().Add(rest), fmt.Sprintf("上游过载，短暂休息 %d 秒", secs), meta, RestLimit, route.SiteId)
		return
	}
	p.Circuits.Block(route.CircuitKey, meta)
}

var serverOverloadedWords = []string{
	"server_is_overloaded", "overloaded_error", "service_unavailable_error",
	"currently overloaded", "at capacity", "model is overloaded",
}

// LooksLikeServerOverloaded 判断是否为上游瞬时容量过载（与配额耗尽隔离，仅做短封顶休息）。
func LooksLikeServerOverloaded(errorBody string) bool {
	if errorBody == "" {
		return false
	}
	lower := strings.ToLower(errorBody)
	for _, w := range serverOverloadedWords {
		if strings.Contains(lower, w) {
			return true
		}
	}
	return false
}

var quotaExhaustionWords = []string{
	"usage_limit_reached", "usage limit", "quota_exceeded", "token_quota_exceeded",
	"insufficient_quota", "insufficient quota", "exceeded your current quota",
	"insufficient_balance", "insufficient balance", "balance_insufficient", "balance is insufficient",
	"insufficient_funds", "insufficient credits", "out of credits", "credits exhausted", "credit exhausted",
	"subscription_sharing_usage_limit_exceeded", "subscription_sharing_workplace_individual_usage_limit_exceeded",
	"billing", "余额不足", "余额已用尽", "额度不足", "额度已用尽", "配额不足", "配额已用尽", "积分不足", "欠费", "用完",
}

var rateLimitOnlyWords = []string{
	"rate limit", "rate_limit", "ratelimit", "too many requests", "per minute", "per_second",
	"try again", "slow down", "请求过于频繁", "稍后重试",
}

// LooksLikeQuotaExhaustion 区分「没额度」与「太快了」两类 429（配额词优先于限流词）。
func LooksLikeQuotaExhaustion(errorBody string) bool {
	if errorBody == "" {
		return false
	}
	lower := strings.ToLower(errorBody)
	for _, w := range quotaExhaustionWords {
		if strings.Contains(lower, w) {
			return true
		}
	}
	for _, w := range rateLimitOnlyWords {
		if strings.Contains(lower, w) {
			return false
		}
	}
	return false
}

// ClientErrorBlocksFallback 开启严格回退且为 400/413/422 且未命中可回退词表 → true（直接回给客户端）。
func ClientErrorBlocksFallback(strictEnabled bool, statusCode int, errorBody string) bool {
	if !strictEnabled {
		return false
	}
	if statusCode != 400 && statusCode != 413 && statusCode != 422 {
		return false
	}
	return !IsClientErrorFallbackWorthy(errorBody)
}

var fallbackWorthyWords = []string{
	"model", "not_found", "no such", "unserved", "unsupported",
	"unavailable", "deprecated", "region", "permission", "invalid_api_key",
	"authentication", "不存在", "不支持", "未开通",
}

// IsClientErrorFallbackWorthy 判断 400/413/422 是否可能是站点侧限制（值得切换下一候选）。
func IsClientErrorFallbackWorthy(errorBody string) bool {
	if strings.TrimSpace(errorBody) == "" {
		return true
	}
	if LooksLikeQuotaExhaustion(errorBody) {
		return true
	}
	lower := strings.ToLower(errorBody)
	// OpenAI/Codex 的 unsupported_value 属于客户端参数值错误，不能仅因包含 "unsupported" 子串而误判为站点级限制。
	sanitized := strings.ReplaceAll(lower, "unsupported_value", "")
	sanitized = strings.ReplaceAll(sanitized, "unsupported value", "")
	for _, w := range fallbackWorthyWords {
		if strings.Contains(sanitized, w) {
			return true
		}
	}
	return false
}

// AttemptTracker 支持 FallbackGroup 语义的候选迭代跟踪器（对齐 .NET RouteAttemptTracker）：
// 仅在存在路由引用分组（UsesGroupedFallback）时对等价有效转发配置去重，绝不合并不同转发参数的候选。
type AttemptTracker struct {
	UsesGroupedFallback bool
	startedKeys         map[string]bool
	failedGroups        map[string]bool
}

// NewAttemptTracker 从候选序列创建尝试跟踪器。
func NewAttemptTracker(routes []*metadata.RouteTarget) *AttemptTracker {
	grouped := false
	for _, r := range routes {
		if r.FallbackGroupId != "" {
			grouped = true
			break
		}
	}
	return &AttemptTracker{
		UsesGroupedFallback: grouped,
		startedKeys:         map[string]bool{},
		failedGroups:        map[string]bool{},
	}
}

func attemptIdentity(route *metadata.RouteTarget) string {
	if route == nil {
		return ""
	}
	h := sha256.New()
	write := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	write(hex.EncodeToString(route.CircuitKey[:]))
	write(strings.ToLower(strings.TrimSpace(route.SiteId)))
	write(strings.ToLower(strings.TrimSpace(route.SiteKeyId)))
	write(strings.TrimSpace(route.UpstreamModelName))
	write(strings.TrimSpace(route.SiteModelName))
	write(strings.ToLower(strings.TrimSpace(route.OverrideReasoningEffort)))
	write(strings.ToLower(strings.TrimSpace(route.ClientEmulation)))
	write(strings.TrimSpace(route.ExtraHeadersJson))
	write(strings.TrimSpace(route.EgressProxyUrl))
	write(strings.TrimSpace(route.GoogleProjectId))
	write(strings.TrimSpace(route.CompatibilityRulesJson))
	return hex.EncodeToString(h.Sum(nil))
}

func (t *AttemptTracker) CanAttempt(route *metadata.RouteTarget) bool {
	if route == nil {
		return false
	}
	if t.UsesGroupedFallback && t.startedKeys[attemptIdentity(route)] {
		return false
	}
	if route.FallbackGroupId != "" && t.failedGroups[route.FallbackGroupId] {
		return false
	}
	return true
}

func (t *AttemptTracker) TryStart(route *metadata.RouteTarget) bool {
	if !t.CanAttempt(route) {
		return false
	}
	if t.UsesGroupedFallback {
		t.startedKeys[attemptIdentity(route)] = true
	}
	return true
}

func (t *AttemptTracker) MarkGroupExhausted(route *metadata.RouteTarget) {
	if route != nil && route.FallbackGroupId != "" {
		t.failedGroups[route.FallbackGroupId] = true
	}
}
