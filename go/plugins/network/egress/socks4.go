package egress

// SOCKS4/4a 拨号器（stdlib 不支持；对齐 .NET SocketsHttpHandler 的 socks4/4a 能力）。
// SOCKS4：客户端本地解析域名；SOCKS4a：域名交由代理解析。userID 走请求首段。

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"
)

const socks4ConnectTimeout = 15 * time.Second

type socks4Dialer struct {
	proxyAddr string // host:port
	socks4a   bool   // true=远端代理解析域名
	userID    string
}

// DialContext 建立经 SOCKS4 代理到 host:port 的 CONNECT 隧道。
func (d *socks4Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" {
		return nil, fmt.Errorf("socks4: 不支持的网络类型 %s", network)
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("socks4: 地址缺少端口: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("socks4: 端口无效: %s", portStr)
	}

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", d.proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("socks4: 连接代理 %s 失败: %w", maskHost(d.proxyAddr), err)
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(socks4ConnectTimeout)
	}
	_ = conn.SetDeadline(deadline)

	// 请求：VER(4) CMD(1) DSTPORT(2) DSTIP(4) USERID(nul) [DOMAIN(nul) for 4a]
	req := make([]byte, 8, 64)
	req[0] = 0x04
	req[1] = 0x01
	binary.BigEndian.PutUint16(req[2:4], uint16(port))
	ip := net.IPv4(0, 0, 0, 1).To4() // 占位；4a 约定 IP 1-3 字节非零表示走域名
	use4a := d.socks4a
	if !use4a {
		resolved, resErr := resolveHost(ctx, host)
		if resErr != nil {
			_ = conn.Close()
			return nil, resErr
		}
		parsed := net.ParseIP(resolved).To4()
		if parsed == nil {
			// 域名解析出的不是 IPv4 → 仅本次拨号升级 4a 语义，不修改共享拨号器字段。
			use4a = true
		} else {
			ip = parsed
		}
	}
	copy(req[4:8], ip)
	userID := []byte(d.userID)
	req = append(req, userID...)
	req = append(req, 0x00) // userID 终止
	if use4a {
		req = append(req, []byte(host)...)
		req = append(req, 0x00) // 域名终止
	}
	if _, err := conn.Write(req); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("socks4: 发送请求失败: %w", err)
	}

	// 响应：VN(1)=0 CD(1) DSTPORT(2) DSTIP(4)
	resp := make([]byte, 8)
	if _, err := io.ReadFull(conn, resp); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("socks4: 读取响应失败: %w", err)
	}
	if resp[0] != 0 {
		_ = conn.Close()
		return nil, errors.New("socks4: 代理响应版本异常")
	}
	switch resp[1] {
	case 90: // 请求批准
	case 91:
		_ = conn.Close()
		return nil, errors.New("socks4: 代理拒绝请求或失败")
	case 92:
		_ = conn.Close()
		return nil, errors.New("socks4: 代理无法连接目标主机")
	case 93:
		_ = conn.Close()
		return nil, errors.New("socks4: 代理拒绝 userID")
	default:
		_ = conn.Close()
		return nil, fmt.Errorf("socks4: 未知响应码 %d", resp[1])
	}

	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func resolveHost(ctx context.Context, host string) (string, error) {
	if ip := net.ParseIP(host); ip != nil {
		return ip.String(), nil
	}
	var resolver net.Resolver
	addrs, err := resolver.LookupHost(ctx, host)
	if err != nil || len(addrs) == 0 {
		return "", fmt.Errorf("socks4: 解析 %s 失败: %v", maskHost(host), err)
	}
	return addrs[0], nil
}

// maskHost 错误脱敏：只保留主机名形态（端口/凭据不外泄）。
func maskHost(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// newSocks4Dialer 构造器（transport.go 使用）。
func newSocks4Dialer(proxyAddr string, socks4a bool, userID string) *socks4Dialer {
	return &socks4Dialer{proxyAddr: proxyAddr, socks4a: socks4a, userID: userID}
}
