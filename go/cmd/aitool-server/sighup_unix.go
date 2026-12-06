//go:build !windows

package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/kaixin1995/AITool/go/internal/tlsconfig"
)

// startSIGHUPCertReloader 监听 Linux/Unix SIGHUP 信号（供 certbot/acme.sh deploy-hook 即时触发零停机证书重载）。
func startSIGHUPCertReloader(ctx context.Context, tlsMgr *tlsconfig.Manager, logger *slog.Logger) {
	if tlsMgr == nil {
		return
	}
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	go func() {
		defer signal.Stop(ch)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ch:
				if info, err := tlsMgr.ReloadCertificate(); err != nil {
					logger.Warn("收到 SIGHUP，但证书热重载失败（保留旧证书）", "error", err)
				} else {
					logger.Info("收到 SIGHUP，HTTPS 证书已即时热重载", "subject", info.Subject, "notAfter", info.NotAfter)
				}
			}
		}
	}()
}
