package parity

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"testing"
)

func nil2ctx() context.Context {
	if c := context.Background(); c != nil {
		return c
	}
	return nil
}

// JSONEqual 语义比对：解析后经 json.Number 保精度 + 规范化序列化（键序归一）比较。
func JSONEqual(a, b []byte) error {
	na, err := normalizeJSON(a)
	if err != nil {
		return fmt.Errorf("左值非法 JSON: %w", err)
	}
	nb, err := normalizeJSON(b)
	if err != nil {
		return fmt.Errorf("右值非法 JSON: %w", err)
	}
	if na != nb {
		return fmt.Errorf("JSON 语义不一致:\n  left  = %s\n  right = %s", na, nb)
	}
	return nil
}

// normalizeJSON 保精度规范化（UseNumber 防超 2^53 损坏；map 键序由 Marshal 归一）。
func normalizeJSON(data []byte) (string, error) {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	out, err := marshalCanonical(v)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// marshalCanonical 规范化序列化：map 键序自动排序；对象递归。
func marshalCanonical(v any) ([]byte, error) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var sb strings.Builder
		sb.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				sb.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			sb.Write(kb)
			sb.WriteByte(':')
			vb, err := marshalCanonical(t[k])
			if err != nil {
				return nil, err
			}
			sb.Write(vb)
		}
		sb.WriteByte('}')
		return []byte(sb.String()), nil
	case []any:
		var sb strings.Builder
		sb.WriteByte('[')
		for i, item := range t {
			if i > 0 {
				sb.WriteByte(',')
			}
			vb, err := marshalCanonical(item)
			if err != nil {
				return nil, err
			}
			sb.Write(vb)
		}
		sb.WriteByte(']')
		return []byte(sb.String()), nil
	case json.Number:
		return []byte(t.String()), nil
	default:
		return json.Marshal(v)
	}
}

// DoJSON 发起 JSON 请求并解包信封；供断言复用。
func DoJSON(t *testing.T, client *http.Client, method, url string, body []byte, header map[string]string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, data
}
