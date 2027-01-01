package config

import (
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// CheckAddr 校验 "主机:端口" 形式的配置项；主机可以为空（通配）、域名、IPv4 或带方括号的 IPv6。
func CheckAddr(name, addr string) error {
	if addr == "" {
		return fmt.Errorf("%s is required", name)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		if strings.Count(addr, ":") > 1 && !strings.Contains(addr, "[") {
			return fmt.Errorf("%s: IPv6 address %q must be enclosed in brackets, for example \"[2001:db8::1]:9001\"", name, addr)
		}
		return fmt.Errorf("%s: invalid address %q, expected host:port: %w", name, addr, err)
	}
	if strings.Contains(host, ":") {
		if _, err := netip.ParseAddr(host); err != nil {
			return fmt.Errorf("%s: invalid IPv6 address %q: %w", name, host, err)
		}
	}
	if n, err := strconv.Atoi(port); err == nil && (n < 0 || n > 65535) {
		return fmt.Errorf("%s: invalid port %q", name, port)
	}
	return nil
}

// ListenNetwork 返回 TCP 监听应使用的网络类型：
//
//	":9001"          同时接受 IPv4 与 IPv6
//	"0.0.0.0:9001"   仅 IPv4
//	"[::]:9001"      仅 IPv6
//
// Go 默认把后两种通配写法都当作双栈。这里必须严格区分，否则“上行只走 IPv4、下行只走 IPv6”的隔离就不成立。
func ListenNetwork(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return "tcp"
	}
	ip, err := netip.ParseAddr(host)
	switch {
	case err != nil:
		return "tcp"
	case ip.Unmap().Is4():
		return "tcp4"
	default:
		return "tcp6"
	}
}
