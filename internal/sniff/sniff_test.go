//go:build linux

package sniff

import (
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func pair(t *testing.T, ln net.Listener) (client, server *net.TCPConn) {
	t.Helper()
	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	s, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(); s.Close() })
	return c.(*net.TCPConn), s.(*net.TCPConn)
}

func addrPort(a net.Addr) netip.AddrPort {
	ap := a.(*net.TCPAddr).AddrPort()
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
}

type recorder struct{ ch chan string }

func (r recorder) Segment(p []byte) { r.ch <- string(p) }
func (r recorder) Flush()           {}

func (r recorder) expect(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-r.ch:
		if got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timeout waiting for %q", want)
	}
}

func sendEOR(t *testing.T, c *net.TCPConn, msgs ...string) {
	t.Helper()
	rc, err := c.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	_ = rc.Write(func(fd uintptr) bool {
		for _, m := range msgs {
			if _, err := unix.SendmsgN(int(fd), []byte(m), nil, nil, unix.MSG_EOR); err != nil {
				t.Error(err)
			}
		}
		return true
	})
}

// 每条连接只收到自己、且只有入站方向的载荷；MSG_EOR 写入各自成段。
func TestDemultiplexesConnections(t *testing.T) {
	if !Supported() {
		t.Skip("needs CAP_NET_RAW")
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c1, s1 := pair(t, ln)
	c2, s2 := pair(t, ln)

	for _, accepted := range []bool{false, true} {
		rx1, rx2, tx1, tx2 := c1, c2, s1, s2
		if accepted {
			rx1, rx2, tx1, tx2 = s1, s2, c1, c2
		}
		var rec [2]recorder
		var stop [2]func()
		for i, c := range []*net.TCPConn{rx1, rx2} {
			rec[i] = recorder{make(chan string, 16)}
			stop[i], err = Attach(Flow{Remote: addrPort(c.RemoteAddr()), Local: addrPort(c.LocalAddr()), Accepted: accepted}, rec[i])
			if err != nil {
				t.Fatal(err)
			}
		}
		if len(taps) != 1 {
			t.Fatalf("connections should share one socket, have %d", len(taps))
		}
		sendEOR(t, rx1, "reverse direction must be ignored")
		_, _ = io.ReadFull(tx1, make([]byte, 33))
		sendEOR(t, tx1, "a1", "a2-longer")
		sendEOR(t, tx2, "b1")
		sendEOR(t, tx1, "a3")
		for _, m := range []string{"a1", "a2-longer", "a3"} {
			rec[0].expect(t, m)
		}
		rec[1].expect(t, "b1")
		stop[0]()
		sendEOR(t, tx1, "after detach")
		sendEOR(t, tx2, "b2")
		rec[1].expect(t, "b2")
		stop[1]()
		stop[1]()
		if len(rec[0].ch) != 0 || len(taps) != 0 {
			t.Fatalf("leftover data=%d taps=%d", len(rec[0].ch), len(taps))
		}
		_, _ = io.ReadFull(rx1, make([]byte, 2+9+2+12))
		_, _ = io.ReadFull(rx2, make([]byte, 4))
	}
}
