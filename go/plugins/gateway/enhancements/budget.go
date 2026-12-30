package enhancements

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kaixin1995/AITool/go/internal/decimal"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

const (
	ticksPerSecond        int64 = 10_000_000
	unixToGregorianTicks  int64 = 62_135_596_800 * ticksPerSecond
	hookValuesBudgetKey         = "gateway.enhancements.budget"
	hookValuesWrapKey           = "http_writer_wrap"
)

// UTCTicksOf 将时间转为 .NET DateTimeOffset.UtcTicks（100ns 粒度，公元 0001-01-01 起算）。
func UTCTicksOf(t time.Time) int64 {
	u := t.UTC()
	return u.Unix()*ticksPerSecond + int64(u.Nanosecond())/100 + unixToGregorianTicks
}

// BudgetGate 按 AccessKeyId 串行化周期预算准入与账本结算（并发下绝不越界）。
type BudgetGate struct {
	mu        sync.Mutex
	locks     map[string]*sync.Mutex
	unsettled sync.Map // keyID(lower) -> struct{}
	inFlight  atomic.Int64
}

func NewBudgetGate() *BudgetGate {
	return &BudgetGate{locks: make(map[string]*sync.Mutex)}
}

func (g *BudgetGate) InFlightBegin() { g.inFlight.Add(1) }
func (g *BudgetGate) InFlightEnd()   { g.inFlight.Add(-1) }
func (g *BudgetGate) InFlight() int64 {
	v := g.inFlight.Load()
	if v < 0 {
		return 0
	}
	return v
}

func (g *BudgetGate) HasUnsettled(keyID string) bool {
	_, ok := g.unsettled.Load(strings.ToLower(strings.TrimSpace(keyID)))
	return ok
}

func (g *BudgetGate) MarkUnsettled(keyID string) {
	g.unsettled.Store(strings.ToLower(strings.TrimSpace(keyID)), struct{}{})
}

func (g *BudgetGate) LockKey(keyID string) func() {
	norm := strings.ToLower(strings.TrimSpace(keyID))
	g.mu.Lock()
	m, ok := g.locks[norm]
	if !ok {
		m = &sync.Mutex{}
		g.locks[norm] = m
	}
	g.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// WindowStart 计算预算周期起始 UTC 时间（day / week 周一零点 / month 月初零点）。
func WindowStart(period string, utc time.Time) time.Time {
	u := utc.UTC()
	dayStart := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
	switch period {
	case "week":
		offset := (int(u.Weekday()) + 6) % 7 // Monday = 0 ... Sunday = 6
		return dayStart.AddDate(0, 0, -offset)
	case "month":
		return time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
	default:
		return dayStart
	}
}

// QueryWindowUsage 汇总单密钥在指定起始 Ticks 之后的用量。
func QueryWindowUsage(ctx context.Context, reader *sql.DB, keyID string, startTicks int64) (tokens int64, cost decimal.Decimal, hasUnpriced bool, err error) {
	if reader == nil {
		return 0, decimal.Zero, false, nil
	}
	rows, err := reader.QueryContext(ctx,
		`SELECT Tokens, CostUsd, Unpriced FROM GatewayRequestMetrics WHERE AccessKeyId = ? COLLATE NOCASE AND StartedUtcTicks >= ?`,
		keyID, startTicks)
	if err != nil {
		return 0, decimal.Zero, false, err
	}
	defer rows.Close()

	for rows.Next() {
		var tok int64
		var cStr string
		var unp bool
		if scanErr := rows.Scan(&tok, &cStr, &unp); scanErr != nil {
			return 0, decimal.Zero, false, scanErr
		}
		tokens += tok
		if d, perr := decimal.Parse(cStr); perr == nil {
			if sum, aerr := decimal.Add(cost, d); aerr == nil {
				cost = sum
			}
		}
		if unp {
			hasUnpriced = true
		}
	}
	return tokens, cost, hasUnpriced, rows.Err()
}

// CheckBudgets 检查某密钥的活跃预算规则；超出返回中文拒接提示。
func CheckBudgets(ctx context.Context, reader *sql.DB, keyID string, budgets []GatewayKeyBudget, nowUTC time.Time) (string, error) {
	for _, b := range budgets {
		startTicks := UTCTicksOf(WindowStart(b.Period, nowUTC))
		tokens, cost, unknown, err := QueryWindowUsage(ctx, reader, keyID, startTicks)
		if err != nil {
			return "", err
		}
		if b.TokenLimit > 0 && tokens >= b.TokenLimit {
			return "当前周期的 token 预算已用完。", nil
		}
		if b.CostLimitUsd.Sign() > 0 && (cost.Cmp(b.CostLimitUsd) >= 0 || unknown) {
			if unknown {
				return "当前周期存在未定价用量，金额预算已暂停。请先配置价格，等待新周期或改用 token 预算。", nil
			}
			return "当前周期的金额预算已用完。", nil
		}
	}
	return "", nil
}

// KeepAliveResponseWriter 线程安全 SSE 心跳包装器：
// 严格仅在至少写出 1 字节且上一帧已以 \n\n 或 \r\n\r\n 完整闭合、响应为 text/event-stream 时才注入 `: keepalive\n\n`。
type KeepAliveResponseWriter struct {
	inner        http.ResponseWriter
	flusher      http.Flusher
	mu           sync.Mutex
	stopCh       chan struct{}
	doneCh       chan struct{}
	stopOnce     sync.Once
	keepAliveSec int
	startedTick  bool
	bytesWritten atomic.Int64
	statusCode   int
	prevByte     byte
	lastByte     byte
	tail4        uint32
}

func WrapKeepAliveResponseWriter(w http.ResponseWriter, keepAliveEnabled bool, keepAliveSeconds int) (*KeepAliveResponseWriter, func()) {
	fl, _ := w.(http.Flusher)
	kw := &KeepAliveResponseWriter{
		inner:        w,
		flusher:      fl,
		keepAliveSec: keepAliveSeconds,
		statusCode:   http.StatusOK,
	}
	if keepAliveEnabled && keepAliveSeconds >= 5 {
		kw.stopCh = make(chan struct{})
		kw.doneCh = make(chan struct{})
		kw.startedTick = true
		go kw.heartbeatLoop()
	}
	return kw, kw.Stop
}

func (k *KeepAliveResponseWriter) Header() http.Header { return k.inner.Header() }

// Unwrap 暴露底层 ResponseWriter，确保 http.NewResponseController(w).SetWriteDeadline 等能力穿透生效。
func (k *KeepAliveResponseWriter) Unwrap() http.ResponseWriter { return k.inner }

func (k *KeepAliveResponseWriter) WriteHeader(code int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.statusCode = code
	k.inner.WriteHeader(code)
}

func (k *KeepAliveResponseWriter) Write(p []byte) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	n, err := k.inner.Write(p)
	if n > 0 {
		k.bytesWritten.Add(int64(n))
		k.recordTail(p[:n])
	}
	return n, err
}

func (k *KeepAliveResponseWriter) Flush() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.flusher != nil {
		k.flusher.Flush()
	}
}

func (k *KeepAliveResponseWriter) BytesWritten() int64 { return k.bytesWritten.Load() }
func (k *KeepAliveResponseWriter) StatusCode() int     { return k.statusCode }

func (k *KeepAliveResponseWriter) recordTail(buf []byte) {
	for _, b := range buf {
		k.prevByte = k.lastByte
		k.lastByte = b
		k.tail4 = (k.tail4 << 8) | uint32(b)
	}
}

func (k *KeepAliveResponseWriter) canEmitHeartbeatLocked() bool {
	if k.bytesWritten.Load() <= 0 {
		return false
	}
	ct := strings.ToLower(k.inner.Header().Get("Content-Type"))
	if !strings.HasPrefix(ct, "text/event-stream") {
		return false
	}
	return (k.prevByte == '\n' && k.lastByte == '\n') || k.tail4 == 0x0d0a0d0a
}

func (k *KeepAliveResponseWriter) heartbeatLoop() {
	defer close(k.doneCh)
	ticker := time.NewTicker(time.Duration(k.keepAliveSec) * time.Second)
	defer ticker.Stop()
	hb := []byte(": keepalive\n\n")
	for {
		select {
		case <-k.stopCh:
			return
		case <-ticker.C:
			k.mu.Lock()
			if k.canEmitHeartbeatLocked() {
				if n, err := k.inner.Write(hb); err == nil {
					k.bytesWritten.Add(int64(n))
					k.recordTail(hb[:n])
					if k.flusher != nil {
						k.flusher.Flush()
					}
				}
			}
			k.mu.Unlock()
		}
	}
}

func (k *KeepAliveResponseWriter) Stop() {
	if !k.startedTick {
		return
	}
	k.stopOnce.Do(func() {
		close(k.stopCh)
		<-k.doneCh
	})
}

// LifecycleHook 挂载到 CompiledPipeline 的第 10 号生命周期钩子（禁用插件即 0 分配摘除）。
type LifecycleHook struct {
	pluginsdk.HookBase
	Settings *SettingsStore
	Gate     *BudgetGate
	Bridge   *VisionBridge
	Reader   *sql.DB
	Writer   *sql.DB
	Pricing  *pricing.Service
	Now      func() time.Time
}

func (h *LifecycleHook) Name() string { return PluginID }

type hookBudgetState struct {
	unlock       func()
	keyID        string
	model        string
	startedAt    time.Time
	startedTicks int64
	reqBytes     int64
	active       bool
	kw           *KeepAliveResponseWriter
	kwStop       func()
	inFlightHeld bool
}

func (h *LifecycleHook) OnRequestReceived(ctx context.Context, hc *pluginsdk.HookContext) (pluginsdk.HookDecision, *pluginsdk.GatewayError) {
	if hc == nil || hc.Envelope == nil {
		return pluginsdk.DecisionContinue, nil
	}
	// 内部自动识图桥接调用：直接跳过预算互斥锁与识图桥接自身，防止自死锁与递归。
	if pluginsdk.IsInternalVisionBridge(ctx) {
		return pluginsdk.DecisionContinue, nil
	}
	now := time.Now().UTC()
	if h.Now != nil {
		now = h.Now().UTC()
	}
	h.Gate.InFlightBegin()
	st := &hookBudgetState{
		startedAt:    now,
		startedTicks: UTCTicksOf(now),
		reqBytes:     int64(len(hc.Envelope.RawBody)),
		inFlightHeld: true,
	}
	hc.Values[hookValuesBudgetKey] = st

	if msg := h.Settings.LoadError(); msg != nil {
		h.releaseState(st)
		return pluginsdk.DecisionAbort, &pluginsdk.GatewayError{
			StatusCode: http.StatusServiceUnavailable,
			Code:       "enhancement_configuration_unavailable",
			Message:    *msg,
		}
	}

	opts := h.Settings.Current()
	hc.Values["gateway.enhancements.loop_detection"] = opts.LoopDetectionEnabled
	hc.Values["gateway.enhancements.extended_head_buffer"] = opts.ExtendedHeadBufferEnabled
	if opts.KeepAliveEnabled {
		hc.Values[hookValuesWrapKey] = func(w http.ResponseWriter) (http.ResponseWriter, func()) {
			kw, stop := WrapKeepAliveResponseWriter(w, opts.KeepAliveEnabled, opts.KeepAliveSeconds)
			st.kw = kw
			st.kwStop = stop
			return kw, stop
		}
	}

	if hc.AccessKey == nil || len(opts.Budgets) == 0 {
		return h.applyVisionBridge(ctx, hc, st)
	}
	var matching []GatewayKeyBudget
	for _, b := range opts.Budgets {
		if strings.EqualFold(b.KeyID, hc.AccessKey.ID) && (b.TokenLimit > 0 || b.CostLimitUsd.Sign() > 0) {
			matching = append(matching, b)
		}
	}
	if len(matching) == 0 {
		return h.applyVisionBridge(ctx, hc, st)
	}

	st.unlock = h.Gate.LockKey(hc.AccessKey.ID)
	st.keyID = hc.AccessKey.ID
	st.model = hc.Envelope.Model
	if h.Gate.HasUnsettled(hc.AccessKey.ID) {
		h.releaseState(st)
		return pluginsdk.DecisionAbort, &pluginsdk.GatewayError{
			StatusCode: http.StatusServiceUnavailable,
			Code:       "budget_settlement_failed",
			Message:    "先前请求用量未能结算，请检查数据库后重启服务。",
		}
	}
	if msg, err := CheckBudgets(ctx, h.Reader, hc.AccessKey.ID, matching, now); err != nil {
		h.releaseState(st)
		return pluginsdk.DecisionAbort, &pluginsdk.GatewayError{
			StatusCode: http.StatusServiceUnavailable,
			Code:       "budget_check_failed",
			Message:    err.Error(),
		}
	} else if msg != "" {
		h.releaseState(st)
		return pluginsdk.DecisionAbort, &pluginsdk.GatewayError{
			StatusCode: http.StatusTooManyRequests,
			Code:       "budget_exceeded",
			Message:    msg,
		}
	}
	st.active = true
	return h.applyVisionBridge(ctx, hc, st)
}

func (h *LifecycleHook) applyVisionBridge(ctx context.Context, hc *pluginsdk.HookContext, st *hookBudgetState) (pluginsdk.HookDecision, *pluginsdk.GatewayError) {
	if h.Bridge == nil {
		return pluginsdk.DecisionContinue, nil
	}
	rewritten, changed, err := h.Bridge.RewriteIfNeeded(ctx, hc)
	if err != nil {
		h.releaseState(st)
		return pluginsdk.DecisionAbort, &pluginsdk.GatewayError{
			StatusCode: http.StatusBadGateway,
			Code:       "vision_bridge_failed",
			Message:    "自动识图失败：" + err.Error(),
		}
	}
	if changed && len(rewritten) > 0 {
		hc.Envelope.RawBody = rewritten
		if st != nil {
			st.reqBytes = int64(len(rewritten))
		}
	}
	return pluginsdk.DecisionContinue, nil
}

func (h *LifecycleHook) OnRequestFinished(ctx context.Context, hc *pluginsdk.HookContext, out *pluginsdk.RequestOutcome) {
	if hc == nil {
		return
	}
	raw, ok := hc.Values[hookValuesBudgetKey]
	if !ok {
		return
	}
	st, ok := raw.(*hookBudgetState)
	if !ok || st == nil {
		return
	}
	defer h.releaseState(st)
	if st.kwStop != nil {
		st.kwStop()
		st.kwStop = nil
	}
	if !st.active || h.Writer == nil || out == nil {
		return
	}
	var respBytes int64
	statusCode := out.StatusCode
	if st.kw != nil {
		respBytes = st.kw.BytesWritten()
		if statusCode == 0 {
			statusCode = st.kw.StatusCode()
		}
	}
	outcomeLabel := "completed"
	if out.Canceled {
		outcomeLabel = "canceled"
	} else if !out.Success || statusCode >= 400 {
		outcomeLabel = "failed"
	}

	var costUsd decimal.Decimal
	var unpriced bool
	if h.Pricing != nil && out.TotalTokens > 0 {
		uc := h.Pricing.CalculateCostUsd(st.model, st.startedAt, out.InputTokens, out.CachedTokens, out.OutputTokens)
		if uc.CostUsd != nil {
			costUsd = *uc.CostUsd
		} else {
			unpriced = true
		}
	}

	row := &domain.GatewayRequestMetric{
		Id:              newGUIDBytes(),
		AccessKeyId:     st.keyID,
		StartedUtcTicks: st.startedTicks,
		RequestBytes:    st.reqBytes,
		ResponseBytes:   respBytes,
		DurationMs:      out.DurationMs,
		StatusCode:      statusCode,
		Tokens:          out.TotalTokens,
		CostUsd:         costUsd,
		Unpriced:        unpriced,
		Outcome:         outcomeLabel,
	}
	if err := storage.Insert(context.Background(), h.Writer, row); err != nil {
		h.Gate.MarkUnsettled(st.keyID)
	}
}

func (h *LifecycleHook) releaseState(st *hookBudgetState) {
	if st == nil {
		return
	}
	if st.kwStop != nil {
		st.kwStop()
		st.kwStop = nil
	}
	if st.unlock != nil {
		st.unlock()
		st.unlock = nil
	}
	if st.inFlightHeld {
		h.Gate.InFlightEnd()
		st.inFlightHeld = false
	}
	st.active = false
}

func newGUIDBytes() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	hx := hex.EncodeToString(b[:])
	return hx[0:8] + "-" + hx[8:12] + "-" + hx[12:16] + "-" + hx[16:20] + "-" + hx[20:32]
}
