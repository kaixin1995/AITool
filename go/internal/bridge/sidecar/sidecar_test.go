package sidecar

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

func TestSidecarTCPAndCrashRecoveryAndTimeout(t *testing.T) {
	// 1. In-process TCP JSON-RPC 2.0 server verifying tool & scorer + timeout
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					var req struct {
						ID     int64  `json:"id"`
						Method string `json:"method"`
					}
					_ = json.Unmarshal(sc.Bytes(), &req)
					if req.Method == "slow.sleep" {
						time.Sleep(500 * time.Millisecond)
					}
					var res any = map[string]any{"content": "ok", "isError": false}
					if req.Method == "route.score" {
						res = map[string]any{"scores": []float64{42.5, 10.0}}
					}
					b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
					_, _ = fmt.Fprintln(c, string(b))
				}
			}(conn)
		}
	}()

	ctx := context.Background()
	p := NewPlugin(Spec{
		ID:           "sidecar.tcp.test",
		Name:         "TCP Sidecar",
		Transport:    "tcp",
		Address:      ln.Addr().String(),
		CallTimeout:  120 * time.Millisecond,
		MaxRestarts:  1,
		EnableScorer: true,
		Tools: []ToolDecl{
			{Name: "sidecar_ping", Description: "Ping sidecar", InputSchema: `{"type":"object"}`},
		},
	}, nil)
	if err := p.Start(ctx, nil); err != nil {
		t.Fatal(err)
	}
	defer p.Stop(ctx)

	res, err := p.tools[0].Execute(ctx, nil, []byte(`{"q":1}`))
	if err != nil || res.Content != "ok" {
		t.Fatalf("sidecar tool failed: res=%+v err=%v", res, err)
	}

	scorer := &sidecarScorer{name: "sidecar.test", cl: p.Client()}
	score := scorer.Score(ctx, &pluginsdk.RouteCandidate{}, &pluginsdk.ProxyRequestEnvelope{Model: "test"})
	if score != 42.5 {
		t.Fatalf("sidecar score mismatch: got=%v want=42.5", score)
	}

	// Timeout enforcement on slow RPC -> must abort cleanly without blocking gateway
	if _, err := p.Client().Call(ctx, "slow.sleep", nil); err == nil {
		t.Fatalf("expected timeout error on slow RPC")
	}

	// 2. Real stdio subprocess crash backoff recovery test (uses current go build/example if go compiler present)
	if _, lerr := exec.LookPath("go"); lerr == nil {
		exDir := t.TempDir()
		marker := filepath.Join(exDir, "crashed.flag")
		src := filepath.Join(exDir, "main.go")
		code := `package main
import ("bufio";"encoding/json";"fmt";"os")
func main(){
	marker := ` + fmt.Sprintf("%q", marker) + `
	s := bufio.NewScanner(os.Stdin)
	for s.Scan() {
		var r struct{ ID int64; Method string }
		_ = json.Unmarshal(s.Bytes(), &r)
		if r.Method == "crash.once" {
			if _, err := os.Stat(marker); os.IsNotExist(err) {
				_ = os.WriteFile(marker, []byte("1"), 0o644)
				os.Exit(2)
			}
		}
		fmt.Printf("{\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"content\":\"recovered\"}}\n", r.ID)
	}
}`
		_ = os.WriteFile(src, []byte(code), 0o644)
		bin := filepath.Join(exDir, "sidecar_test_bin")
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
		if bOut, berr := exec.Command("go", "build", "-o", bin, src).CombinedOutput(); berr == nil {
			sc := NewClient(Spec{
				Transport:   "stdio",
				Command:     bin,
				CallTimeout: 3 * time.Second,
				MaxRestarts: 2,
			}, nil)
			if err := sc.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer sc.Stop(ctx)
			// Calling crash.once crashes child -> auto-restarts and succeeds on retry!
			out, rerr := sc.Call(ctx, "crash.once", nil)
			if rerr != nil || !strings.Contains(string(out), "recovered") || sc.Restarts() < 1 {
				t.Fatalf("expected crash auto-recovery, out=%s restarts=%d err=%v", out, sc.Restarts(), rerr)
			}
		} else {
			t.Logf("skipping compiled stdio test: %s", bOut)
		}
	}
}
