//go:build windows

package main

import (
	"context"
	"log/slog"

	"github.com/kaixin1995/AITool/go/internal/tlsconfig"
)

// startSIGHUPCertReloader Windows 下无 SIGHUP，证书热重载由 60s 文件轮询与管理后台按钮触发。
func startSIGHUPCertReloader(context.Context, *tlsconfig.Manager, *slog.Logger) {}
