//go:build windows

package netpolicy

import (
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows/registry"
)

const (
	winInetRegPath      = `Software\Microsoft\Windows\CurrentVersion\Internet Settings`
	winInetCacheTTL     = 3 * time.Second
)

type winInetProxySnapshot struct {
	enabled  bool
	server   string
	override string
	expires  time.Time
}

var (
	winInetMu    sync.Mutex
	winInetCache winInetProxySnapshot
)

func platformSystemProxy(u *url.URL) (*url.URL, error) {
	if strings.TrimSpace(os.Getenv("AI_TOOL_DISABLE_WIN_SYSPROXY")) == "1" {
		return nil, nil
	}
	snap := readWinInetProxySnapshot()
	if !snap.enabled || snap.server == "" {
		return nil, nil
	}
	if shouldBypassWinInetProxy(u.Hostname(), u.Port(), snap.override) {
		return nil, nil
	}
	return parseWinInetProxyServer(u.Scheme, snap.server)
}

func readWinInetProxySnapshot() winInetProxySnapshot {
	now := time.Now()
	winInetMu.Lock()
	if now.Before(winInetCache.expires) {
		s := winInetCache
		winInetMu.Unlock()
		return s
	}
	winInetMu.Unlock()

	fresh := queryWinInetRegistry()
	fresh.expires = now.Add(winInetCacheTTL)

	winInetMu.Lock()
	winInetCache = fresh
	winInetMu.Unlock()
	return fresh
}

func queryWinInetRegistry() winInetProxySnapshot {
	k, err := registry.OpenKey(registry.CURRENT_USER, winInetRegPath, registry.QUERY_VALUE)
	if err != nil {
		return winInetProxySnapshot{}
	}
	defer func() { _ = k.Close() }()

	en, _, err := k.GetIntegerValue("ProxyEnable")
	if err != nil || en == 0 {
		return winInetProxySnapshot{}
	}
	server, _, err := k.GetStringValue("ProxyServer")
	if err != nil {
		return winInetProxySnapshot{}
	}
	override, _, _ := k.GetStringValue("ProxyOverride")
	return winInetProxySnapshot{
		enabled:  true,
		server:   strings.TrimSpace(server),
		override: strings.TrimSpace(override),
	}
}
