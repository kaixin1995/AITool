package netpolicy

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// SystemProxy 返回请求应当使用的系统/环境代理（nil 表示直连）。
// 规则：
//  1. 本机回环地址（localhost / 127.0.0.1 / ::1）永远直连，不被系统代理或环境变量劫持；
//  2. 若进程显式配置了 HTTP_PROXY / HTTPS_PROXY / ALL_PROXY 环境变量，优先遵循环境变量及 NO_PROXY；
//  3. 否则在 Windows 下自动读取注册表 Internet Settings 系统代理（带短 TTL 缓存实时跟随 Clash/v2rayN 开关）。
func SystemProxy(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	u := req.URL
	host := u.Hostname()
	if isLoopbackHost(host) {
		return nil, nil
	}
	if hasEnvProxyConfigured() {
		return envProxyForURL(u)
	}
	return platformSystemProxy(u)
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func hasEnvProxyConfigured() bool {
	return firstNonEmptyEnv("HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy") != ""
}

func envProxyForURL(u *url.URL) (*url.URL, error) {
	noProxy := firstNonEmptyEnv("NO_PROXY", "no_proxy")
	if noProxy != "" && shouldBypassNoProxy(u, noProxy) {
		return nil, nil
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	var raw string
	switch scheme {
	case "https", "wss":
		raw = firstNonEmptyEnv("HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy")
	default:
		raw = firstNonEmptyEnv("HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy")
	}
	if raw == "" {
		return nil, nil
	}
	return normalizeProxyURL(raw, "http")
}

func normalizeProxyURL(raw, defaultScheme string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if !strings.Contains(s, "://") {
		s = defaultScheme + "://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return nil, err
	}
	return u, nil
}

func shouldBypassNoProxy(u *url.URL, noProxy string) bool {
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https", "wss":
			port = "443"
		case "http", "ws":
			port = "80"
		}
	}
	ip := net.ParseIP(host)

	for _, rawEntry := range strings.Split(noProxy, ",") {
		entry := strings.ToLower(strings.TrimSpace(rawEntry))
		if entry == "" {
			continue
		}
		if entry == "*" {
			return true
		}
		// CIDR 匹配
		if strings.Contains(entry, "/") {
			if _, ipNet, err := net.ParseCIDR(entry); err == nil && ip != nil && ipNet.Contains(ip) {
				return true
			}
			continue
		}
		// 分离可选端口
		entryHost, entryPort := entry, ""
		if h, p, err := net.SplitHostPort(entry); err == nil {
			entryHost, entryPort = strings.Trim(h, "[]"), p
		} else {
			entryHost = strings.Trim(entry, "[]")
		}
		if entryPort != "" && entryPort != port {
			continue
		}
		if entryHost == host {
			return true
		}
		trimmed := strings.TrimPrefix(entryHost, ".")
		if trimmed != "" && (host == trimmed || strings.HasSuffix(host, "."+trimmed)) {
			return true
		}
	}
	return false
}

// parseWinInetProxyServer 解析 Windows 注册表 Internet Settings 的 ProxyServer 字符串。
// 支持全部三种常见形态：
//   - "127.0.0.1:10808"
//   - "http://127.0.0.1:10808" / "socks5://127.0.0.1:10809"
//   - "http=127.0.0.1:10808;https=127.0.0.1:10808;socks=127.0.0.1:10809"
func parseWinInetProxyServer(scheme, proxyServer string) (*url.URL, error) {
	raw := strings.TrimSpace(proxyServer)
	if raw == "" {
		return nil, nil
	}
	// 无分号且无 '=' 键值对：全局统一代理地址
	if !strings.Contains(raw, "=") {
		return normalizeProxyURL(raw, "http")
	}

	entries := map[string]string{}
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ';' || r == ' ' || r == '\t'
	})
	for _, f := range fields {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if k != "" && v != "" {
			entries[k] = v
		}
	}
	if len(entries) == 0 {
		return nil, nil
	}

	reqScheme := strings.ToLower(strings.TrimSpace(scheme))
	var candidates []string
	switch reqScheme {
	case "https", "wss":
		candidates = []string{"https", "http", "socks5", "socks"}
	default:
		candidates = []string{"http", "https", "socks5", "socks"}
	}
	for _, key := range candidates {
		val, ok := entries[key]
		if !ok || val == "" {
			continue
		}
		defScheme := "http"
		if key == "socks" || key == "socks5" {
			defScheme = "socks5"
		}
		return normalizeProxyURL(val, defScheme)
	}
	return nil, nil
}

// shouldBypassWinInetProxy 解析 Windows 注册表 ProxyOverride 绕过列表（分号分隔，支持 <local> 与 * 通配符）。
func shouldBypassWinInetProxy(host, port, proxyOverride string) bool {
	if strings.TrimSpace(proxyOverride) == "" {
		return false
	}
	h := strings.ToLower(strings.TrimSpace(host))
	hp := h
	if port != "" {
		hp = h + ":" + port
	}
	isIP := net.ParseIP(h) != nil

	for _, raw := range strings.Split(proxyOverride, ";") {
		pat := strings.ToLower(strings.TrimSpace(raw))
		if pat == "" {
			continue
		}
		if pat == "<local>" {
			if !isIP && !strings.Contains(h, ".") {
				return true
			}
			continue
		}
		// 去掉可选协议前缀（如 http://192.168.*）
		if idx := strings.Index(pat, "://"); idx >= 0 {
			pat = pat[idx+3:]
		}
		if strings.Contains(pat, ":") {
			if wildcardMatch(pat, hp) {
				return true
			}
		} else if wildcardMatch(pat, h) {
			return true
		}
	}
	return false
}

// wildcardMatch 极简无回溯爆炸的 '*' 通配符匹配（区分位置、调用方已统一小写）。
func wildcardMatch(pattern, s string) bool {
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(s) {
		if pi < len(pattern) && pattern[pi] == s[si] {
			pi++
			si++
		} else if pi < len(pattern) && pattern[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}
