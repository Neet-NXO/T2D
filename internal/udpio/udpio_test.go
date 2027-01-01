package udpio

import (
	"bytes"
	"net"
	"net/netip"
	"testing"
	"time"

	"t2d/internal/bufpool"
)

func listen(t *testing.T) (*Conn, netip.AddrPort) {
	t.Helper()
	c, err := Listen(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, c.UDPConn().LocalAddr().(*net.UDPAddr).AddrPort()
}

func collect(t *testing.T, c *Conn, n int) (pkts [][]byte, from netip.AddrPort) {
	t.Helper()
	_ = c.UDPConn().SetReadDeadline(time.Now().Add(3 * time.Second))
	rx := c.NewRx()
	for len(pkts) < n {
		if _, err := rx.Read(func(p []byte, f netip.AddrPort, _ *bufpool.Chunk) {
			pkts = append(pkts, append([]byte{}, p...))
			from = f
		}); err != nil {
			t.Fatalf("after %d of %d packets: %v", len(pkts), n, err)
		}
	}
	return pkts, from
}

// 长短混排、含空包和最大包，数据报边界与内容必须原样保留；GSO 开关两种路径都要覆盖。
func TestBatchPreservesDatagrams(t *testing.T) {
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
	want = append(want, bytes.Repeat([]byte{9}, 65507))
	for _, gso := range []bool{true, false} {
		rx, addr := listen(t)
		tx, txAddr := listen(t)
		if !gso {
			tx.gso.Store(false)
		}
		if n, err := tx.NewTx().Send(want, addr); n != len(want) || err != nil {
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
		_, _ = tx.Send([][]byte{[]byte("x")}, netip.AddrPort{})
		time.Sleep(5 * time.Millisecond)
	}
	back, err := Listen(net.UDPAddrFromAddrPort(addr), 1<<20)
	if err != nil {
		t.Skip("port taken")
	}
	defer back.Close()
	if n, err := tx.Send([][]byte{[]byte("a"), []byte("bb")}, netip.AddrPort{}); n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if got, _ := collect(t, back, 2); string(got[0]) != "a" || string(got[1]) != "bb" {
		t.Fatalf("got %q", got)
	}
}

func TestReadReturnsClosed(t *testing.T) {
	c, _ := listen(t)
	time.AfterFunc(20*time.Millisecond, func() { c.Close() })
	if _, err := c.NewRx().Read(func([]byte, netip.AddrPort, *bufpool.Chunk) {}); !IsClosed(err) {
		t.Fatalf("err=%v", err)
	}
}
