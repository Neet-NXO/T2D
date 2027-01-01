package config

import (
	"strings"
	"testing"
)

func TestCheckAddr(t *testing.T) {
	for _, ok := range []string{":9001", "0.0.0.0:9001", "127.0.0.1:51820", "[::]:9001", "[::1]:51820", "[2001:db8::1]:9001", "[fe80::1%eth0]:9001", "vpn.example.com:9001", "localhost:http"} {
		if err := CheckAddr("x", ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, c := range []struct{ addr, hint string }{
		{"", "required"}, {"9001", "host:port"}, {"2001:db8::1:9001", "brackets"}, {"::1", "brackets"},
		{"[2001:zz::1]:9001", "invalid IPv6"}, {"1.2.3.4:70000", "invalid port"},
	} {
		err := CheckAddr("server_upstream", c.addr)
		if err == nil || !strings.Contains(err.Error(), c.hint) || !strings.Contains(err.Error(), "server_upstream") {
			t.Errorf("%q: err=%v, want hint %q", c.addr, err, c.hint)
		}
	}
}

func TestListenNetwork(t *testing.T) {
	for addr, want := range map[string]string{
		":9001": "tcp", "0.0.0.0:9001": "tcp4", "192.0.2.1:9001": "tcp4", "[::]:9001": "tcp6", "[2001:db8::1]:9001": "tcp6", "host:9001": "tcp",
		"[::ffff:192.0.2.1]:9001": "tcp4",
	} {
		if got := ListenNetwork(addr); got != want {
			t.Errorf("%q: %s want %s", addr, got, want)
		}
	}
}
