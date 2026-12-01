//go:build !windows

package sidecar

import (
	"context"
	"errors"
	"net"
	"time"
)

func dialNamedPipe(_ context.Context, _ string, _ time.Duration) (net.Conn, error) {
	return nil, errors.New("named pipe transport is only supported on Windows; use unix socket on POSIX")
}
