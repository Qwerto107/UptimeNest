// Package netguard 在实际建立出站连接前校验目标 IP，防御云元数据 SSRF 与 DNS 重绑定。
package netguard

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

var ErrBlockedTarget = errors.New("目标地址不允许访问")

func blockPrivateTargets() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv("UPTIMENEST_BLOCK_PRIVATE_TARGETS")))
	return v == "1" || v == "true" || v == "yes"
}

// CheckAddr 始终拦截链路本地/云元数据（如 169.254.169.254、fe80::/10）与未指定/多播地址；
// 开启 UPTIMENEST_BLOCK_PRIVATE_TARGETS 时进一步拦截私网与环回地址。
func CheckAddr(addr netip.Addr) error {
	addr = addr.WithZone("").Unmap()
	if !addr.IsValid() || addr.IsUnspecified() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() {
		return ErrBlockedTarget
	}
	// IPv4 0.0.0.0/8 保留网段
	if addr.Is4() && addr.As4()[0] == 0 {
		return ErrBlockedTarget
	}
	if blockPrivateTargets() && (addr.IsLoopback() || addr.IsPrivate()) {
		return ErrBlockedTarget
	}
	return nil
}

// DialControl 供 net.Dialer.Control 使用，在连接建立前校验内核实际要连接的 IP。
func DialControl(_ string, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w", ErrBlockedTarget)
	}
	return CheckAddr(addr)
}

// NewDialer 返回带出站 IP 安全校验的 Dialer。
func NewDialer() *net.Dialer {
	return &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   DialControl,
	}
}

// SanitizeURLError 清除 *url.Error 中的查询参数与用户信息，避免令牌随错误消息写入历史表。
func SanitizeURLError(err error) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) || urlErr.URL == "" {
		return err
	}
	parsed, parseErr := url.Parse(urlErr.URL)
	if parseErr != nil || (parsed.RawQuery == "" && parsed.User == nil) {
		return err
	}
	parsed.User = nil
	if parsed.RawQuery != "" {
		parsed.RawQuery = "redacted"
	}
	clone := *urlErr
	clone.URL = parsed.String()
	return &clone
}
