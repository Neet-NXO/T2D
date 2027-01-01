//go:build linux

package tcpopt

import (
	"context"
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

// 回归：服务端接受的连接必须带上全部关键选项（Go 默认的 MPTCP 监听会让它们静默失效）。
func TestAcceptedConnectionsAreTuned(t *testing.T) {
	lc := net.ListenConfig{Control: Control(1 << 20)}
	lc.SetMultipathTCP(false)
	ln, err := lc.Listen(context.Background(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rc, err := s.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	_ = rc.Control(func(fd uintptr) {
		for name, o := range map[string][2]int{
			"TCP_USER_TIMEOUT": {unix.TCP_USER_TIMEOUT, int(userTimeout.Milliseconds())},
			"TCP_NODELAY":      {unix.TCP_NODELAY, 1},
			"TCP_RTO_MAX_MS":   {tcpRTOMaxMs, int(rtoMax.Milliseconds())},
		} {
			got, err := unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, o[0])
			if err == unix.ENOPROTOOPT {
				t.Logf("%s not supported by this kernel", name)
				continue
			}
			if err != nil || got != o[1] {
				t.Errorf("%s=%d want %d (err=%v)", name, got, o[1], err)
			}
		}
	})
	if LossTolerant() && Congestion(rc) != preferredCC {
		t.Errorf("congestion control %q", Congestion(rc))
	}
	if in, ok := Query(rc); !ok || in.MSS == 0 {
		t.Errorf("tcp info unavailable: %+v", in)
	}
	if got := InStartup(rc); got != LossTolerant() {
		t.Errorf("fresh connection: startup=%v, bbr=%v", got, LossTolerant())
	}
	SetUnsentLimit(rc, 1<<16)
	if err := WaitWritable(rc); err != nil {
		t.Errorf("fresh connection should be writable: %v", err)
	}
}
