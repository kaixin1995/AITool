package enhancements

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

const (
	maxSearchBytes = 2_000_000
	maxMCPBytes    = 4_000_000
	maxImageBytes  = 12_000_000
)

// GatewayToolRequest 搜索与识图统一入参。
type GatewayToolRequest struct {
	Query    string `json:"query"`
	ImageURL string `json:"imageUrl"`
}

// LocalChatInvoker 在进程内直调已接入鉴权与路由体系的 /v1/chat/completions（供识图复用策略与计费）。
type LocalChatInvoker func(ctx context.Context, authHeader, sessionID string, body []byte) (statusCode int, respBody []byte, err error)

// ToolRouterDeps 工具 HTTP (/v1/tools/*) 与无状态 MCP (/mcp/aitool) 共享依赖。
type ToolRouterDeps struct {
	Settings      *SettingsStore
	Metadata      *metadata.Cache
	HTTPClient    *http.Client
	LocalChat     LocalChatInvoker
	PipelineTools func() []pluginsdk.GatewayToolPlugin
}

type toolRuntime struct {
	d ToolRouterDeps
}

func (tr *toolRuntime) httpClient() *http.Client {
	if tr.d.HTTPClient != nil {
		return tr.d.HTTPClient
	}
	return &http.Client{
		Timeout: 60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (tr *toolRuntime) authenticateAccessKey(ctx context.Context, r *http.Request) (*domain.ProxyAccessKey, string) {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	token := ""
	if len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
		token = strings.TrimSpace(auth[7:])
	}
	if tr.d.Metadata == nil || token == "" {
		return nil, auth
	}
	ak, err := tr.d.Metadata.ValidateAccessKey(ctx, token)
	if err != nil {
		return nil, auth
	}
	return ak, auth
}

func (tr *toolRuntime) isToolAllowed(keyID string, allowed []string) bool {
	return slices.ContainsFunc(allowed, func(id string) bool {
		return strings.EqualFold(strings.TrimSpace(id), strings.TrimSpace(keyID))
	})
}

func (tr *toolRuntime) mountV1Tools(r chi.Router) {
	r.Post("/tools/search", tr.handleSearch)
	r.Post("/tools/describe-image", tr.handleDescribeImage)
}

func (tr *toolRuntime) mountMCP(r chi.Router) {
	r.Post("/aitool", tr.handleMCPRpc)
}

func (tr *toolRuntime) handleSearch(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	ak, _ := tr.authenticateAccessKey(ctx, r)
	if ak == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	opts := tr.d.Settings.Current()
	if !tr.isToolAllowed(ak.Id, opts.ToolAllowedKeyIDs) {
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "当前密钥未获授权使用辅助工具。"})
		return
	}
	var input GatewayToolRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "请输入 1–4000 字符的搜索内容。"})
		return
	}
	if strings.TrimSpace(input.Query) == "" || len([]rune(input.Query)) > 4000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "请输入 1–4000 字符的搜索内容。"})
		return
	}
	if strings.TrimSpace(opts.SearchEndpoint) == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"message": "尚未配置搜索服务。"})
		return
	}

	raw, status, msg := tr.execSearchRaw(ctx, opts, input.Query)
	if status != http.StatusOK {
		writeJSON(w, status, map[string]string{"message": msg})
		return
	}
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil || root == nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"message": "搜索服务未返回 JSON。"})
		return
	}
	arr, ok := root["results"].([]any)
	if !ok {
		writeJSON(w, http.StatusBadGateway, map[string]string{"message": "搜索服务返回格式不兼容，请使用 SearXNG JSON 搜索接口。"})
		return
	}
	type searchItem struct {
		Title   any `json:"title"`
		URL     any `json:"url"`
		Content any `json:"content"`
	}
	items := make([]searchItem, 0, minInt(10, len(arr)))
	for i := 0; i < len(arr) && i < 10; i++ {
		if m, ok := arr[i].(map[string]any); ok {
			items = append(items, searchItem{Title: m["title"], URL: m["url"], Content: m["content"]})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": items})
}

func (tr *toolRuntime) execSearchRaw(ctx context.Context, opts GatewayEnhancementOptions, query string) ([]byte, int, string) {
	sep := "?"
	if strings.Contains(opts.SearchEndpoint, "?") {
		sep = "&"
	}
	target := opts.SearchEndpoint + sep + "format=json&q=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, http.StatusBadGateway, "搜索服务请求失败或响应超出大小限制。"
	}
	if opts.SearchAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+opts.SearchAPIKey)
	}
	resp, err := tr.httpClient().Do(req)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, http.StatusGatewayTimeout, "搜索服务超时。"
		}
		return nil, http.StatusBadGateway, "搜索服务请求失败或响应超出大小限制。"
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, http.StatusBadGateway, "搜索服务请求失败。"
	}
	body, err := readWithCap(resp.Body, maxSearchBytes)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			return nil, http.StatusBadGateway, "搜索结果过大。"
		}
		return nil, http.StatusBadGateway, "搜索服务请求失败或响应超出大小限制。"
	}
	return body, http.StatusOK, ""
}

func (tr *toolRuntime) handleDescribeImage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	ak, authHeader := tr.authenticateAccessKey(ctx, r)
	if ak == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	opts := tr.d.Settings.Current()
	if !tr.isToolAllowed(ak.Id, opts.ToolAllowedKeyIDs) {
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "当前密钥未获授权使用辅助工具。"})
		return
	}
	if strings.TrimSpace(opts.VisionRoute) == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"message": "尚未配置识图路由。"})
		return
	}
	rawIn, err := io.ReadAll(io.LimitReader(r.Body, maxImageBytes+65536))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "图片必须为 HTTPS 地址或图片 data URL。"})
		return
	}
	var probe struct {
		Query    *string `json:"query"`
		ImageURL *string `json:"imageUrl"`
	}
	if json.Unmarshal(rawIn, &probe) != nil || probe.ImageURL == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "图片必须为 HTTPS 地址或图片 data URL。"})
		return
	}
	queryVal := ""
	if probe.Query != nil {
		queryVal = *probe.Query
	}
	imgVal := *probe.ImageURL
	if len([]rune(queryVal)) > 4000 || len(imgVal) > maxImageBytes {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "图片必须为 HTTPS 地址或图片 data URL。"})
		return
	}
	if !strings.HasPrefix(imgVal, "data:image/") {
		u, uerr := url.Parse(imgVal)
		if uerr != nil || !u.IsAbs() || u.Scheme != "https" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "图片必须为 HTTPS 地址或图片 data URL。"})
			return
		}
	}
	if tr.d.LocalChat == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"message": "当前宿主不支持内部识图调用。"})
		return
	}
	prompt := strings.TrimSpace(queryVal)
	if prompt == "" {
		prompt = "Describe this image accurately for a coding assistant."
	}
	payload, _ := json.Marshal(map[string]any{
		"model":  opts.VisionRoute,
		"stream": false,
		"messages": []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{"type": "text", "text": prompt},
					{"type": "image_url", "image_url": map[string]any{"url": imgVal}},
				},
			},
		},
	})
	status, respBody, lerr := tr.d.LocalChat(ctx, authHeader, "vision-"+strings.ReplaceAll(newGUIDBytes(), "-", ""), payload)
	if lerr != nil {
		if ctx.Err() == context.DeadlineExceeded {
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{"message": "识图服务超时。"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"message": "识图路由请求失败或响应超出大小限制。"})
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(respBody)
}

func (tr *toolRuntime) handleMCPRpc(w http.ResponseWriter, r *http.Request) {
	reqCtx := r.Context()
	ctx, cancel := context.WithTimeout(reqCtx, 90*time.Second)
	defer cancel()

	ak, authHeader := tr.authenticateAccessKey(ctx, r)
	if ak == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var rpc map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 2*1024*1024)).Decode(&rpc); err != nil || rpc == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "MCP 请求必须使用 JSON-RPC 2.0。"})
		return
	}
	if ver, _ := rpc["jsonrpc"].(string); ver != "2.0" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "MCP 请求必须使用 JSON-RPC 2.0。"})
		return
	}
	method, _ := rpc["method"].(string)
	if strings.HasPrefix(method, "notifications/") {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	idVal := rpc["id"]
	okRPC := func(res any) {
		writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": idVal, "result": res})
	}
	errRPC := func(code int, msg string) {
		writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": idVal, "error": map[string]any{"code": code, "message": msg}})
	}

	switch method {
	case "initialize":
		okRPC(map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "aitool", "version": "1.0"},
		})
		return
	case "ping":
		okRPC(map[string]any{})
		return
	}

	opts := tr.d.Settings.Current()
	builtinAllowed := tr.isToolAllowed(ak.Id, opts.ToolAllowedKeyIDs)
	servers := make([]GatewayMcpServer, 0)
	for _, srv := range opts.McpServers {
		if srv.Enabled && tr.isToolAllowed(ak.Id, srv.AllowedKeyIDs) {
			servers = append(servers, srv)
		}
	}

	switch method {
	case "tools/list":
		tools := make([]any, 0)
		if builtinAllowed && len(opts.SearchEndpoint) > 0 {
			tools = append(tools, map[string]any{
				"name":        pluginsdk.ToolWebSearch,
				"description": "Search the web using the administrator-configured search service.",
				"inputSchema": json.RawMessage(searchInputSchema),
			})
		}
		if builtinAllowed && len(opts.VisionRoute) > 0 {
			tools = append(tools, map[string]any{
				"name":        pluginsdk.ToolDescribeImage,
				"description": "Describe an image using the administrator-configured vision route. This sends the image to that model and incurs model usage.",
				"inputSchema": json.RawMessage(describeInputSchema),
			})
		}
		if tr.d.PipelineTools != nil && builtinAllowed {
			for _, t := range tr.d.PipelineTools() {
				name := t.ToolName()
				if name == pluginsdk.ToolWebSearch || name == pluginsdk.ToolDescribeImage {
					continue
				}
				var schema any = json.RawMessage(t.InputSchema())
				if len(t.InputSchema()) == 0 {
					schema = map[string]any{"type": "object"}
				}
				tools = append(tools, map[string]any{
					"name":        name,
					"description": t.Description(),
					"inputSchema": schema,
				})
			}
		}
		for _, srv := range servers {
			res, rerr := tr.callRemoteMCP(ctx, srv, "tools/list", map[string]any{})
			if rerr != nil {
				if errors.Is(rerr, context.DeadlineExceeded) && reqCtx.Err() == nil {
					errRPC(-32000, "MCP 上游调用超时。")
					return
				}
				errRPC(-32000, rerr.Error())
				return
			}
			if listed, ok := res["tools"].([]any); ok {
				for _, rawTool := range listed {
					if m, ok := rawTool.(map[string]any); ok {
						cp := make(map[string]any, len(m))
						for k, v := range m {
							cp[k] = v
						}
						n, _ := cp["name"].(string)
						cp["name"] = srv.Name + "__" + n
						tools = append(tools, cp)
					}
				}
			}
		}
		okRPC(map[string]any{"tools": tools})
		return

	case "tools/call":
		params, _ := rpc["params"].(map[string]any)
		if params == nil {
			errRPC(-32602, "工具不存在或当前密钥无权访问。")
			return
		}
		toolName, _ := params["name"].(string)
		argsMap, _ := params["arguments"].(map[string]any)
		if argsMap == nil {
			argsMap = map[string]any{}
		}
		if builtinAllowed && toolName == pluginsdk.ToolDescribeImage && len(opts.VisionRoute) > 0 {
			argBytes, _ := json.Marshal(argsMap)
			reqHTTP, _ := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/tools/describe-image", bytes.NewReader(argBytes))
			reqHTTP.Header.Set("Authorization", authHeader)
			rec := newCaptureWriter()
			tr.handleDescribeImage(rec, reqHTTP)
			okRPC(map[string]any{
				"isError": rec.status < 200 || rec.status >= 300,
				"content": []map[string]any{{"type": "text", "text": rec.buf.String()}},
			})
			return
		}
		if builtinAllowed && toolName == pluginsdk.ToolWebSearch && len(opts.SearchEndpoint) > 0 {
			q, _ := argsMap["query"].(string)
			if len([]rune(q)) < 1 || len([]rune(q)) > 4000 {
				errRPC(-32602, "搜索内容长度无效。")
				return
			}
			raw, status, msg := tr.execSearchRaw(ctx, opts, q)
			if status != http.StatusOK {
				errRPC(-32000, msg)
				return
			}
			var parsed map[string]any
			if json.Unmarshal(raw, &parsed) != nil || parsed == nil {
				errRPC(-32000, "上游搜索返回非 JSON 响应，已拒绝透传。")
				return
			}
			safeJSON, _ := json.Marshal(parsed)
			okRPC(map[string]any{
				"content": []map[string]any{{"type": "text", "text": string(safeJSON)}},
			})
			return
		}
		if tr.d.PipelineTools != nil && builtinAllowed {
			for _, t := range tr.d.PipelineTools() {
				if t.ToolName() == toolName {
					argBytes, _ := json.Marshal(argsMap)
					res, err := t.Execute(ctx, nil, argBytes)
					if err != nil {
						errRPC(-32000, err.Error())
						return
					}
					okRPC(map[string]any{
						"isError": res.IsError,
						"content": []map[string]any{{"type": "text", "text": res.Content}},
					})
					return
				}
			}
		}
		var target *GatewayMcpServer
		for i := range servers {
			if strings.HasPrefix(toolName, servers[i].Name+"__") {
				target = &servers[i]
				break
			}
		}
		if target == nil {
			errRPC(-32602, "工具不存在或当前密钥无权访问。")
			return
		}
		cpParams := make(map[string]any, len(params))
		for k, v := range params {
			cpParams[k] = v
		}
		cpParams["name"] = strings.TrimPrefix(toolName, target.Name+"__")
		res, rerr := tr.callRemoteMCP(ctx, *target, "tools/call", cpParams)
		if rerr != nil {
			errRPC(-32000, rerr.Error())
			return
		}
		okRPC(res)
		return
	default:
		errRPC(-32601, "Method not found")
	}
}

func (tr *toolRuntime) callRemoteMCP(ctx context.Context, srv GatewayMcpServer, method string, params map[string]any) (map[string]any, error) {
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	var sessionID string
	send := func(m string, p any) (map[string]any, error) {
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  m,
			"params":  p,
		})
		req, err := http.NewRequestWithContext(cctx, http.MethodPost, srv.URL, bytes.NewReader(body))
		if err != nil {
			return nil, errors.New("MCP 上游调用失败。")
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-03-26")
		if sessionID != "" {
			req.Header.Set("Mcp-Session-Id", sessionID)
		}
		if srv.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+srv.APIKey)
		}
		resp, err := tr.httpClient().Do(req)
		if err != nil {
			if cctx.Err() == context.DeadlineExceeded {
				return nil, context.DeadlineExceeded
			}
			return nil, errors.New("MCP 上游调用失败。")
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, errors.New("MCP 上游调用失败。")
		}
		if sid := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); sid != "" {
			sessionID = sid
		}
		raw, rerr := readWithCap(resp.Body, maxMCPBytes)
		if rerr != nil {
			if errors.Is(rerr, errTooLarge) {
				return nil, errors.New("MCP 返回内容过大。")
			}
			return nil, errors.New("MCP 上游调用失败。")
		}
		payload := parseMCPPayload(string(raw))
		if payload == nil {
			return nil, errors.New("MCP 返回格式无效。")
		}
		if payload["error"] != nil {
			return nil, errors.New("MCP 上游返回错误。")
		}
		res, ok := payload["result"].(map[string]any)
		if !ok {
			return nil, errors.New("MCP 返回格式无效。")
		}
		return res, nil
	}

	if _, err := send("initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "aitool", "version": "1.0"},
	}); err != nil {
		return nil, err
	}

	defer func() {
		if sessionID != "" {
			dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer dcancel()
			dreq, err := http.NewRequestWithContext(dctx, http.MethodDelete, srv.URL, nil)
			if err == nil {
				dreq.Header.Set("Mcp-Session-Id", sessionID)
				dreq.Header.Set("MCP-Protocol-Version", "2025-03-26")
				if srv.APIKey != "" {
					dreq.Header.Set("Authorization", "Bearer "+srv.APIKey)
				}
				if dresp, derr := tr.httpClient().Do(dreq); derr == nil {
					_ = dresp.Body.Close()
				}
			}
		}
	}()

	ackBody := []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	ackReq, err := http.NewRequestWithContext(cctx, http.MethodPost, srv.URL, bytes.NewReader(ackBody))
	if err != nil {
		return nil, errors.New("MCP 上游调用失败。")
	}
	ackReq.Header.Set("Content-Type", "application/json")
	ackReq.Header.Set("Accept", "application/json, text/event-stream")
	ackReq.Header.Set("MCP-Protocol-Version", "2025-03-26")
	if sessionID != "" {
		ackReq.Header.Set("Mcp-Session-Id", sessionID)
	}
	if srv.APIKey != "" {
		ackReq.Header.Set("Authorization", "Bearer "+srv.APIKey)
	}
	ackResp, err := tr.httpClient().Do(ackReq)
	if err != nil {
		return nil, errors.New("MCP 上游调用失败。")
	}
	_ = ackResp.Body.Close()
	if ackResp.StatusCode < 200 || ackResp.StatusCode >= 300 {
		return nil, errors.New("MCP 上游调用失败。")
	}

	result, err := send(method, params)
	if err != nil {
		return nil, err
	}
	if method != "tools/list" {
		return result, nil
	}

	all := make([]any, 0)
	if arr, ok := result["tools"].([]any); ok {
		all = append(all, arr...)
	}
	seen := map[string]struct{}{}
	for {
		cursor, _ := result["nextCursor"].(string)
		if cursor == "" {
			break
		}
		if _, dup := seen[cursor]; dup || len(seen) >= 32 || len(all) > 2000 {
			return nil, errors.New("MCP 工具分页超过限制或重复。")
		}
		seen[cursor] = struct{}{}
		result, err = send("tools/list", map[string]any{"cursor": cursor})
		if err != nil {
			return nil, err
		}
		if page, ok := result["tools"].([]any); ok {
			all = append(all, page...)
		}
	}
	return map[string]any{"tools": all}, nil
}

func parseMCPPayload(body string) map[string]any {
	trimmed := strings.TrimSpace(body)
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(trimmed), &obj) == nil {
			return obj
		}
		return nil
	}
	var last map[string]any
	for _, line := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		var obj map[string]any
		if json.Unmarshal([]byte(raw), &obj) == nil && obj["id"] != nil {
			last = obj
		}
	}
	return last
}

var errTooLarge = errors.New("response too large")

func readWithCap(r io.Reader, capBytes int) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, int64(capBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > capBytes {
		return nil, errTooLarge
	}
	return b, nil
}

type captureWriter struct {
	hdr    http.Header
	status int
	buf    bytes.Buffer
}

func newCaptureWriter() *captureWriter {
	return &captureWriter{hdr: http.Header{}, status: http.StatusOK}
}

func (c *captureWriter) Header() http.Header         { return c.hdr }
func (c *captureWriter) WriteHeader(code int)        { c.status = code }
func (c *captureWriter) Write(p []byte) (int, error) { return c.buf.Write(p) }

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

const (
	searchInputSchema   = `{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`
	describeInputSchema = `{"type":"object","properties":{"imageUrl":{"type":"string"},"query":{"type":"string"}},"required":["imageUrl"]}`
)
