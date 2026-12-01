// Package sidecar 实现 Tier 3A 进程外扩展桥（G9.4）：
// 通过轻量 JSON-RPC 2.0（stdio / Unix Socket / TCP / Windows Named Pipe）支持任意语言
// 挂载自定义工具、路由评分器、站点额度与事件监听，并带严格超时、异常重启退避与主进程故障隔离。
package sidecar

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// Spec 单个 Sidecar 扩展进程配置。
type Spec struct {
	ID            string        `json:"id" toml:"id"`
	Name          string        `json:"name" toml:"name"`
	Transport     string        `json:"transport" toml:"transport"` // stdio | unix | tcp | pipe
	Command       string        `json:"command,omitempty" toml:"command"`
	Args          []string      `json:"args,omitempty" toml:"args"`
	Address       string        `json:"address,omitempty" toml:"address"` // unix/tcp/pipe address
	CallTimeout   time.Duration `json:"callTimeout,omitempty"`
	MaxRestarts   int           `json:"maxRestarts,omitempty"`
	Tools         []ToolDecl    `json:"tools,omitempty"`
	EnableScorer  bool          `json:"enableScorer,omitempty"`
	SubscribeAll  bool          `json:"subscribeAll,omitempty"`
}

type ToolDecl struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	InputSchema string `json:"inputSchema"`
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// Client 管理一个 Sidecar 插件的传输连接、进程监督（退避重启）与 JSON-RPC 2.0 调用。
type Client struct {
	spec    Spec
	logger  *slog.Logger
	reqSeq  atomic.Int64
	callMu  sync.Mutex // 串行化单管道 JSON-RPC 请求响应，避免并发交叉读行
	procMu  sync.Mutex
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	reader  *bufio.Reader
	conn    net.Conn
	closed  atomic.Bool
	restarts atomic.Int32
}

func NewClient(spec Spec, logger *slog.Logger) *Client {
	if spec.CallTimeout <= 0 {
		spec.CallTimeout = 3 * time.Second
	}
	if spec.Transport == "" {
		spec.Transport = "stdio"
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{spec: spec, logger: logger}
}

func (c *Client) Start(ctx context.Context) error {
	c.procMu.Lock()
	defer c.procMu.Unlock()
	if c.closed.Load() {
		return errors.New("sidecar client closed")
	}
	return c.connectLocked(ctx)
}

func (c *Client) connectLocked(ctx context.Context) error {
	c.cleanupTransportLocked()
	switch strings.ToLower(strings.TrimSpace(c.spec.Transport)) {
	case "unix", "tcp", "pipe":
		addr := c.spec.Address
		netw := strings.ToLower(c.spec.Transport)
		if netw == "pipe" {
			// Named pipe / local socket via dial helper
			conn, err := dialNamedPipe(ctx, addr, c.spec.CallTimeout)
			if err != nil {
				return err
			}
			c.conn = conn
			c.reader = bufio.NewReader(conn)
			return nil
		}
		d := net.Dialer{Timeout: c.spec.CallTimeout}
		conn, err := d.DialContext(ctx, netw, addr)
		if err != nil {
			return err
		}
		c.conn = conn
		c.reader = bufio.NewReader(conn)
		return nil

	default: // stdio
		if strings.TrimSpace(c.spec.Command) == "" {
			return errors.New("sidecar stdio requires non-empty command")
		}
		cmd := exec.Command(c.spec.Command, c.spec.Args...)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			_ = stdin.Close()
			return err
		}
		if err := cmd.Start(); err != nil {
			_ = stdin.Close()
			return err
		}
		c.cmd = cmd
		c.stdin = stdin
		c.reader = bufio.NewReader(stdout)
		return nil
	}
}

func (c *Client) cleanupTransportLocked() {
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
	if c.stdin != nil {
		_ = c.stdin.Close()
		c.stdin = nil
	}
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
		_ = c.cmd.Wait()
		c.cmd = nil
	}
	c.reader = nil
}

// Call 执行超时受控的 JSON-RPC 2.0 远程过程调用；连接断开时尝试带退避重启（最多 MaxRestarts 次）。
func (c *Client) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c.closed.Load() {
		return nil, errors.New("sidecar client stopped")
	}
	cctx, cancel := context.WithTimeout(ctx, c.spec.CallTimeout)
	defer cancel()

	c.callMu.Lock()
	defer c.callMu.Unlock()

	res, err := c.callOnceLocked(cctx, method, params)
	if err == nil {
		return res, nil
	}
	if cctx.Err() != nil {
		return nil, cctx.Err()
	}

	maxR := c.spec.MaxRestarts
	if maxR <= 0 {
		maxR = 2
	}
	for attempt := 1; attempt <= maxR; attempt++ {
		backoff := time.Duration(attempt*attempt*50) * time.Millisecond
		select {
		case <-cctx.Done():
			return nil, cctx.Err()
		case <-time.After(backoff):
		}
		c.procMu.Lock()
		cerr := c.connectLocked(cctx)
		c.restarts.Add(1)
		c.procMu.Unlock()
		if cerr != nil {
			continue
		}
		res, err = c.callOnceLocked(cctx, method, params)
		if err == nil {
			return res, nil
		}
	}
	return nil, fmt.Errorf("sidecar rpc %s failed after retries: %w", method, err)
}

func (c *Client) callOnceLocked(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.procMu.Lock()
	if c.reader == nil || (c.stdin == nil && c.conn == nil) {
		if err := c.connectLocked(ctx); err != nil {
			c.procMu.Unlock()
			return nil, err
		}
	}
	var w io.Writer = c.stdin
	if c.conn != nil {
		w = c.conn
	}
	r := c.reader
	c.procMu.Unlock()

	id := c.reqSeq.Add(1)
	line, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return nil, err
	}
	line = append(line, '\n')

	type ioResult struct {
		raw []byte
		err error
	}
	ch := make(chan ioResult, 1)
	go func() {
		if _, werr := w.Write(line); werr != nil {
			ch <- ioResult{err: werr}
			return
		}
		respBytes, rerr := r.ReadBytes('\n')
		ch <- ioResult{raw: respBytes, err: rerr}
	}()

	select {
	case <-ctx.Done():
		// 超时强制销毁传输句柄以防阻塞挂死进程
		c.procMu.Lock()
		c.cleanupTransportLocked()
		c.procMu.Unlock()
		return nil, ctx.Err()
	case ioRes := <-ch:
		if ioRes.err != nil {
			c.procMu.Lock()
			c.cleanupTransportLocked()
			c.procMu.Unlock()
			return nil, ioRes.err
		}
		var resp rpcResponse
		if uerr := json.Unmarshal(ioRes.raw, &resp); uerr != nil {
			return nil, uerr
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("sidecar error (%d): %s", resp.Error.Code, resp.Error.Message)
		}
		return resp.Result, nil
	}
}

func (c *Client) Restarts() int32 { return c.restarts.Load() }

func (c *Client) Stop(context.Context) error {
	c.closed.Store(true)
	c.procMu.Lock()
	c.cleanupTransportLocked()
	c.procMu.Unlock()
	return nil
}

// Plugin 将 Sidecar 实例包装为标准微内核 Plugin（自动挂载 Tools / RouteCandidateScorer / Event）。
type Plugin struct {
	spec   Spec
	client *Client
	tools  []*sidecarTool
}

func NewPlugin(spec Spec, logger *slog.Logger) *Plugin {
	cl := NewClient(spec, logger)
	p := &Plugin{spec: spec, client: cl}
	for _, t := range spec.Tools {
		p.tools = append(p.tools, &sidecarTool{spec: spec, decl: t, cl: cl})
	}
	return p
}

func (p *Plugin) Client() *Client { return p.client }

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:             p.spec.ID,
		Name:           p.spec.Name,
		Version:        "1.0.0",
		Category:       pluginsdk.CategoryGateway,
		Source:         "sidecar",
		Capabilities:   []pluginsdk.Capability{pluginsdk.CapNetworkOutbound},
		DefaultEnabled: true,
		Description:    "[Sidecar 进程外插件] transport=" + p.spec.Transport,
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	for _, t := range p.tools {
		reg.AddGatewayTool(t)
	}
	if p.spec.EnableScorer {
		reg.AddRouteScorer(&sidecarScorer{name: p.spec.ID + ".scorer", cl: p.client})
	}
	if p.spec.SubscribeAll {
		reg.SubscribeEvent([]string{pluginsdk.EventMetadataChanged, pluginsdk.EventAccountChanged, pluginsdk.EventProxyFinished}, func(ctx context.Context, evt pluginsdk.Event) error {
			_, err := p.client.Call(ctx, "hook.on_event", evt)
			return err
		})
	}
	return nil
}

func (p *Plugin) Start(ctx context.Context, _ pluginsdk.Runtime) error {
	return p.client.Start(ctx)
}

func (p *Plugin) Reload(context.Context, json.RawMessage) error { return nil }
func (p *Plugin) Stop(ctx context.Context) error                 { return p.client.Stop(ctx) }

type sidecarTool struct {
	spec Spec
	decl ToolDecl
	cl   *Client
}

func (t *sidecarTool) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{ID: t.spec.ID + "." + t.decl.Name, Name: t.decl.Name, Version: "1.0.0", Category: pluginsdk.CategoryGateway}
}
func (t *sidecarTool) Register(pluginsdk.Registrar) error              { return nil }
func (t *sidecarTool) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (t *sidecarTool) Reload(context.Context, json.RawMessage) error  { return nil }
func (t *sidecarTool) Stop(context.Context) error                     { return nil }
func (t *sidecarTool) ToolName() string                               { return t.decl.Name }
func (t *sidecarTool) Description() string                            { return t.decl.Description }
func (t *sidecarTool) InputSchema() []byte {
	if strings.TrimSpace(t.decl.InputSchema) == "" {
		return []byte(`{"type":"object"}`)
	}
	return []byte(t.decl.InputSchema)
}

func (t *sidecarTool) Execute(ctx context.Context, _ pluginsdk.Runtime, args json.RawMessage) (pluginsdk.ToolResult, error) {
	raw, err := t.cl.Call(ctx, "tool.execute", map[string]any{
		"name":      t.decl.Name,
		"arguments": args,
	})
	if err != nil {
		return pluginsdk.ToolResult{Content: err.Error(), IsError: true}, err
	}
	var res pluginsdk.ToolResult
	if json.Unmarshal(raw, &res) == nil && (res.Content != "" || res.IsError) {
		return res, nil
	}
	return pluginsdk.ToolResult{Content: string(raw)}, nil
}

type sidecarScorer struct {
	name string
	cl   *Client
}

func (s *sidecarScorer) Name() string {
	if s.name != "" {
		return s.name
	}
	return "sidecar"
}

func (s *sidecarScorer) Score(ctx context.Context, cand *pluginsdk.RouteCandidate, env *pluginsdk.ProxyRequestEnvelope) float64 {
	raw, err := s.cl.Call(ctx, "route.score", map[string]any{
		"model":      env.Model,
		"candidate":  cand,
		"candidates": []pluginsdk.RouteCandidate{*cand},
	})
	if err != nil {
		return 0
	}
	var out struct {
		Score  *float64  `json:"score"`
		Scores []float64 `json:"scores"`
	}
	if err := json.Unmarshal(raw, &out); err == nil {
		if out.Score != nil {
			return *out.Score
		}
		if len(out.Scores) > 0 {
			return out.Scores[0]
		}
	}
	return 0
}
