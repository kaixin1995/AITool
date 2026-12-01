// Package example_sidecar 示例 Tier 3A 进程外 JSON-RPC 2.0 扩展插件（可用任何语言实现）。
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
)

func main() {
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &req) != nil {
			continue
		}
		var result any
		switch req.Method {
		case "manifest":
			result = map[string]any{"name": "example-sidecar", "capabilities": []string{"tool", "route_scorer", "event"}}
		case "tool.execute":
			result = map[string]any{"content": "sidecar_ok:" + string(req.Params), "isError": false}
		case "route.score":
			result = map[string]any{"score": 100.0, "scores": []float64{100.0}}
		default:
			result = map[string]any{"ack": true}
		}
		out, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		})
		fmt.Println(string(out))
	}
}
