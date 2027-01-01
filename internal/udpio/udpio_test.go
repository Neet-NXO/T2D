package udpio

import (
	"bytes"
	"net"
	"net/netip"
	"testing"
	"time"
)

func listen(t *testing.T) (*Conn, netip.AddrPort) { return listenOn(t, "127.0.0.1:0") }

func listenOn(t *testing.T, addr string) (*Conn, netip.AddrPort) {
	t.Helper()
	ua, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Listen(ua, 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, c.UDPConn().LocalAddr().(*net.UDPAddr).AddrPort()
}

func needIPv6(t *testing.T) {
	t.Helper()
	c, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 unavailable: %v", err)
	}
	c.Close()
}

func collect(t *testing.T, c *Conn, n int) (pkts [][]byte, from netip.AddrPort) {
	t.Helper()
	_ = c.UDPConn().SetReadDeadline(time.Now().Add(3 * time.Second))
	rx := c.NewRx()
	for len(pkts) < n {
		if _, err := rx.Read(func(p *Packet) {
			pkts = append(pkts, append([]byte{}, p.Data...))
			from = p.From
		}); err != nil {
			t.Fatalf("after %d of %d packets: %v", len(pkts), n, err)
		}
	}
	return pkts, from
}

// 长短混排、含空包和最大包，数据报边界与内容必须原样保留；GSO 开关两种路径都要覆盖。
func TestBatchPreservesDatagrams(t *testing.T) { testBatch(t, "127.0.0.1:0", 65507) }

func TestBatchPreservesDatagramsIPv6(t *testing.T) {
	needIPv6(t)
	testBatch(t, "[::1]:0", 65527)
}

func testBatch(t *testing.T, listen string, largest int) {
	var want [][]byte
	for i := 0; i < 300; i++ {
		size := 1420
		switch i % 10 {
		case 3:
			size = 80
		case 7:
			size = 1421
		case 9:
			size = 0
		}
		want = append(want, bytes.Repeat([]byte{byte(i)}, size))
	}
	want = append(want, bytes.Repeat([]byte{9}, largest))
	for _, gso := range []bool{true, false} {
		rx, addr := listenOn(t, listen)
		tx, txAddr := listenOn(t, listen)
		if !gso {
			tx.gso.Store(false)
		}
		if n, err := tx.NewTx().Send(want, addr, Local{}); n != len(want) || err != nil {
			t.Fatalf("gso=%v sent %d err=%v", gso, n, err)
		}
		got, from := collect(t, rx, len(want))
		if from != txAddr {
			t.Fatalf("source %v want %v", from, txAddr)
		}
		for i := range want {
			if !bytes.Equal(got[i], want[i]) {
				t.Fatalf("gso=%v packet %d: %d bytes, want %d", gso, i, len(got[i]), len(want[i]))
			}
		}
	}
}

func TestConnectedSocketSurvivesRefused(t *testing.T) {
	rx, addr := listen(t)
	rx.Close()
	c, err := Dial(net.UDPAddrFromAddrPort(addr), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	tx := c.NewTx()
	for i := 0; i < 5; i++ { // 对端未监听：ICMP 错误不应让套接字失效
		_, _ = tx.Send([][]byte{[]byte("x")}, netip.AddrPort{}, Local{})
		time.Sleep(5 * time.Millisecond)
	}
	back, err := Listen(net.UDPAddrFromAddrPort(addr), 1<<20)
	if err != nil {
		t.Skip("port taken")
	}
	defer back.Close()
	if n, err := tx.Send([][]byte{[]byte("a"), []byte("bb")}, netip.AddrPort{}, Local{}); n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if got, _ := collect(t, back, 2); string(got[0]) != "a" || string(got[1]) != "bb" {
		t.Fatalf("got %q", got)
	}
}

func TestReadReturnsClosed(t *testing.T) {
	c, _ := listen(t)
	time.AfterFunc(20*time.Millisecond, func() { c.Close() })
	if _, err := c.NewRx().Read(func(*Packet) {}); !IsClosed(err) {
		t.Fatalf("err=%v", err)
	}
}

// 监听通配地址时，回包必须从对端访问的那个地址发出：已连接的 UDP 客户端会丢弃来自其它地址的包。
func TestReplyUsesArrivalAddress(t *testing.T) {
	cases := []struct{ name, listen, dial string }{
		{"ipv4", "0.0.0.0:0", "127.0.0.2"},
		{"ipv6", "[::]:0", "::1"},
		{"dual-stack v4", "[::]:0", "127.0.0.3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name != "ipv4" {
				needIPv6(t)
			}
			srv, addr := listenOn(t, tc.listen)
			want := netip.MustParseAddr(tc.dial)
			cl, err := Dial(net.UDPAddrFromAddrPort(netip.AddrPortFrom(want, addr.Port())), 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer cl.Close()
			out := [][]byte{bytes.Repeat([]byte("a"), 1200), bytes.Repeat([]byte("b"), 1200), []byte("c")} // 同时覆盖 GSO 与 PKTINFO 共存
			if n, err := cl.NewTx().Send(out, netip.AddrPort{}, Local{}); n != 3 || err != nil {
				t.Fatalf("n=%d err=%v", n, err)
			}
			_ = srv.UDPConn().SetReadDeadline(time.Now().Add(3 * time.Second))
			rx, tx, got := srv.NewRx(), srv.NewTx(), 0
			for got < 3 {
				var from netip.AddrPort
				var local Local
				var echo [][]byte
				if _, err := rx.Read(func(p *Packet) {
					from, local = p.From, p.Local
					echo = append(echo, append([]byte{}, p.Data...))
				}); err != nil {
					t.Fatal(err)
				}
				if local.Addr != want {
					t.Fatalf("arrival address %v want %v", local.Addr, want)
				}
				if n, err := tx.Send(echo, from, local); n != len(echo) || err != nil {
					t.Fatalf("reply n=%d err=%v", n, err)
				}
				got += len(echo)
			}
			back, _ := collect(t, cl, 3)
			for i := range out {
				if !bytes.Equal(back[i], out[i]) {
					t.Fatalf("packet %d: %d bytes", i, len(back[i]))
				}
			}
			// 源地址已从本机移除时应自动退回由内核选择，且不得误关 GSO
			gso := srv.GSO()
			gone := Local{Addr: netip.MustParseAddr("192.0.2.77")}
			if want.Is6() {
				gone.Addr = netip.MustParseAddr("2001:db8::77")
			}
			if n, err := tx.Send(out, cl.UDPConn().LocalAddr().(*net.UDPAddr).AddrPort(), gone); n != 3 || err != nil {
				t.Fatalf("stale source: n=%d err=%v", n, err)
			}
			if srv.GSO() != gso {
				t.Fatal("GSO disabled by a stale source address")
			}
		})
	}
}
