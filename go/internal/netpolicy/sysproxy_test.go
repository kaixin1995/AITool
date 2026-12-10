package netpolicy

import (
	"net/http"
	"net/url"
	"testing"
)

func TestSystemProxyLoopbackAlwaysDirect(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9999")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9999")
	for _, raw := range []string{
		"http://127.0.0.1:15029/health",
		"http://localhost:11434/v1/chat/completions",
		"http://[::1]:8080/test",
	} {
		req, _ := http.NewRequest(http.MethodGet, raw, nil)
		got, err := SystemProxy(req)
		if err != nil || got != nil {
			t.Fatalf("回环地址 %q 应强制直连，实际 got=%v err=%v", raw, got, err)
		}
	}
}

func TestSystemProxyEnvPriorityAndNoProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:7890")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:7891")
	t.Setenv("NO_PROXY", "internal.local,.corp.example,10.0.0.0/8")

	reqHTTPS, _ := http.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/wham/usage", nil)
	got, err := SystemProxy(reqHTTPS)
	if err != nil || got == nil || got.String() != "http://127.0.0.1:7891" {
		t.Fatalf("HTTPS 期望走 HTTPS_PROXY，实际 got=%v err=%v", got, err)
	}

	reqHTTP, _ := http.NewRequest(http.MethodGet, "http://example.com/", nil)
	gotHTTP, err := SystemProxy(reqHTTP)
	if err != nil || gotHTTP == nil || gotHTTP.String() != "http://127.0.0.1:7890" {
		t.Fatalf("HTTP 期望走 HTTP_PROXY，实际 got=%v err=%v", gotHTTP, err)
	}

	for _, bypassURL := range []string{
		"https://internal.local/api",
		"https://sub.corp.example/v1",
		"http://10.12.34.56:8080/health",
	} {
		req, _ := http.NewRequest(http.MethodGet, bypassURL, nil)
		p, err := SystemProxy(req)
		if err != nil || p != nil {
			t.Fatalf("命中 NO_PROXY 的 %q 应直连，实际 got=%v err=%v", bypassURL, p, err)
		}
	}
}

func TestParseWinInetProxyServerFormats(t *testing.T) {
	cases := []struct {
		scheme string
		raw    string
		want   string
	}{
		{"https", "127.0.0.1:10808", "http://127.0.0.1:10808"},
		{"http", "http://127.0.0.1:7890", "http://127.0.0.1:7890"},
		{"https", "socks5://127.0.0.1:10809", "socks5://127.0.0.1:10809"},
		{"https", "http=127.0.0.1:8080;https=127.0.0.1:8443;socks=127.0.0.1:1080", "http://127.0.0.1:8443"},
		{"http", "http=127.0.0.1:8080;https=127.0.0.1:8443;socks=127.0.0.1:1080", "http://127.0.0.1:8080"},
		{"https", "socks=127.0.0.1:10809", "socks5://127.0.0.1:10809"},
	}
	for _, tc := range cases {
		got, err := parseWinInetProxyServer(tc.scheme, tc.raw)
		if err != nil || got == nil || got.String() != tc.want {
			t.Errorf("parseWinInetProxyServer(%q, %q) = (%v, %v), want %q", tc.scheme, tc.raw, got, err, tc.want)
		}
	}
}

func TestShouldBypassWinInetProxy(t *testing.T) {
	override := "localhost;127.*;10.*;192.168.*;*.local;<local>"
	bypass := []struct{ host, port string }{
		{"192.168.1.10", "8080"},
		{"10.0.0.5", "443"},
		{"api.local", "443"},
		{"intranet", "80"},
	}
	for _, c := range bypass {
		if !shouldBypassWinInetProxy(c.host, c.port, override) {
			t.Errorf("期望绕过代理: host=%q port=%q", c.host, c.port)
		}
	}
	proxy := []struct{ host, port string }{
		{"chatgpt.com", "443"},
		{"auth.openai.com", "443"},
		{"1.1.1.1", "443"},
	}
	for _, c := range proxy {
		if shouldBypassWinInetProxy(c.host, c.port, override) {
			t.Errorf("不应绕过代理: host=%q port=%q", c.host, c.port)
		}
	}
}

var _ = url.URL{}
