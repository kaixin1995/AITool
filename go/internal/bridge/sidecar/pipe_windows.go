//go:build windows

package sidecar

import (
	"context"
	"net"
	"os"
	"time"
)

// dialNamedPipe 在 Windows 打开 \\.\pipe\... 命名管道作为 net.Conn 使用。
func dialNamedPipe(ctx context.Context, addr string, timeout time.Duration) (net.Conn, error) {
	deadline := time.Now().Add(timeout)
	for {
		f, err := os.OpenFile(addr, os.O_RDWR, 0)
		if err == nil {
			conn, ferr := net.FileConn(f)
			_ = f.Close()
			if ferr == nil {
				return conn, nil
			}
			// Fallback: wrap *os.File directly if Winsock FileConn rejects pipe handle.
			return &filePipeConn{File: f, name: addr}, nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

type filePipeConn struct {
	*os.File
	name string
}

type pipeAddr string

func (p pipeAddr) Network() string { return "pipe" }
func (p pipeAddr) String() string  { return string(p) }

func (f *filePipeConn) LocalAddr() net.Addr  { return pipeAddr(f.name) }
func (f *filePipeConn) RemoteAddr() net.Addr { return pipeAddr(f.name) }
func (f *filePipeConn) SetDeadline(t time.Time) error {
	return f.File.SetDeadline(t)
}
func (f *filePipeConn) SetReadDeadline(t time.Time) error  { return f.File.SetReadDeadline(t) }
func (f *filePipeConn) SetWriteDeadline(t time.Time) error { return f.File.SetWriteDeadline(t) }
