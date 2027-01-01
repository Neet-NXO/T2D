package lane

import (
	"encoding/binary"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"t2d/internal/crypto"
	"t2d/internal/reorder"
	"t2d/internal/sniff"
	"t2d/internal/tcpopt"
	"t2d/internal/txq"
	"t2d/internal/wire"
)

func tcpPair(t testing.TB) (client, server *net.TCPConn) { return tcpPairOn(t, "127.0.0.1:0") }

func tcpPairOn(t testing.TB, listen string) (client, server *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		t.Skipf("%s unavailable: %v", listen, err)
	}
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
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

func suite(t testing.TB, typ crypto.CipherType, password string) *crypto.Suite {
	t.Helper()
	s, err := crypto.NewSuite(crypto.Config{Type: typ, Password: password})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func handshake(t testing.TB, cs, ss *crypto.Suite, role wire.Role) (cl, sv *Conn, cerr, serr error) {
	t.Helper()
	return handshakeOn(t, "127.0.0.1:0", cs, ss, role)
}

func handshakeOn(t testing.TB, listen string, cs, ss *crypto.Suite, role wire.Role) (cl, sv *Conn, cerr, serr error) {
	t.Helper()
	a, b := tcpPairOn(t, listen)
	tcpopt.Apply(a)
	tcpopt.Apply(b)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var hello *wire.Hello
		sv, hello, serr = Server(b, ss, wire.RoleUpstream, wire.HelloAck{Lanes: 5}, 0)
		if serr != nil {
			b.Close()
		} else if hello.Lane != 3 {
			serr = errors.New("wrong lane id")
		}
	}()
	var ack *wire.HelloAck
	cl, ack, cerr = Client(a, cs, wire.Hello{Role: role, Lane: 3}, 0)
	if cerr == nil && ack.Lanes != 5 {
		cerr = errors.New("wrong ack")
	}
	if cerr != nil {
		a.Close()
	}
	<-done
	return
}

func TestHandshakeMismatches(t *testing.T) {
	aes := func(p string) *crypto.Suite { return suite(t, crypto.CipherAES128GCM, p) }
	none := suite(t, crypto.CipherNone, "")
	if _, _, ce, se := handshake(t, aes("a"), aes("a"), wire.RoleUpstream); ce != nil || se != nil {
		t.Fatalf("matching config: client=%v server=%v", ce, se)
	}
	for name, c := range map[string][2]*crypto.Suite{
		"password": {aes("a"), aes("b")},
		"cipher":   {none, aes("a")},
		"cipher2":  {aes("a"), none},
	} {
		_, _, ce, se := handshake(t, c[0], c[1], wire.RoleUpstream)
		if ce == nil || se == nil {
			t.Errorf("%s mismatch accepted: client=%v server=%v", name, ce, se)
		}
		if ce != nil && !strings.Contains(ce.Error(), "upstream_crypto") {
			t.Errorf("%s: client error gives no hint: %v", name, ce)
		}
	}
	if _, _, ce, se := handshake(t, none, none, wire.RoleDownstream); ce == nil || se == nil || !strings.Contains(se.Error(), "swapped") {
		t.Errorf("role mismatch: client=%v server=%v", ce, se)
	}
}

func TestLegacyPeerIsReported(t *testing.T) {
	a, b := tcpPair(t)
	_, _ = a.Write([]byte("TCPP\x01\x01legacy header.............."))
	if _, _, err := Server(b, suite(t, crypto.CipherNone, ""), wire.RoleUpstream, wire.HelloAck{}, 0); !errors.Is(err, ErrLegacyPeer) {
		t.Fatalf("err=%v", err)
	}
}

// 数据面在普通记录与分片两种模式之间来回切换，必须做到不丢、不重、有序。
func TestDataSurvivesModeSwitching(t *testing.T) {
	for _, tc := range []struct {
		typ    crypto.CipherType
		listen string
	}{
		{crypto.CipherNone, "127.0.0.1:0"}, {crypto.CipherXOR, "127.0.0.1:0"}, {crypto.CipherAES256GCM, "127.0.0.1:0"},
		{crypto.CipherXChaCha20Poly1305, "127.0.0.1:0"}, {crypto.CipherAES256GCM, "[::1]:0"},
	} {
		t.Run(string(tc.typ)+"@"+tc.listen, func(t *testing.T) {
			s := suite(t, tc.typ, "pw")
			cl, sv, ce, se := handshakeOn(t, tc.listen, s, s, wire.RoleUpstream)
			if ce != nil || se != nil {
				t.Fatal(ce, se)
			}
			const total = 20000
			var hold atomic.Int64
			hold.Store(int64(time.Minute))
			var st reorder.Stats
			var mu sync.Mutex
			last, got, bad := int64(-1), 0, 0
			buf := reorder.New(func(pkts [][]byte) {
				mu.Lock()
				defer mu.Unlock()
				for _, p := range pkts {
					i := binary.BigEndian.Uint32(p)
					if int64(i) <= last || len(p) != size(i) || p[len(p)-1] != byte(i) {
						bad++
					}
					last = int64(i)
					got++
				}
			}, &hold, &st)
			go func() { _ = sv.PingLoop() }()
			go func() {
				_ = sv.ReadLoop(Receiver{Data: func(kind wire.Kind, session uint32, items []reorder.Item) {
					if kind != wire.KindData || session != 7 {
						t.Errorf("kind=%d session=%d", kind, session)
					}
					buf.Push(items)
				}})
			}()
			go func() { _ = cl.ReadLoop(Receiver{}) }()

			q := txq.New(64 << 20)
			var sharded atomic.Int64
			go func() {
				_ = cl.WriteLoop(q, func(_, cur tcpopt.Info) Advice {
					if n := sharded.Add(1); n%4 < 2 {
						return Advice{Loss: 0.03}
					}
					return Advice{}
				})
			}()
			f := txq.NewFlow(7)
			b := q.NewBatch()
			for i := uint32(0); i < total; {
				for j := 0; j < 25 && i < total; j++ {
					p := make([]byte, size(i))
					binary.BigEndian.PutUint32(p, i)
					p[len(p)-1] = byte(i)
					b.Add(f, p, nil)
					i++
				}
				b.Commit()
				for q.Backlog() > 1<<20 {
					time.Sleep(time.Millisecond)
				}
				if i%2000 == 0 {
					time.Sleep(20 * time.Millisecond)
				}
			}
			// AQM 可以主动丢包，但除此之外每个包都必须送达：送达数 + 丢弃数 = 总数。
			deadline := time.Now().Add(20 * time.Second)
			for {
				mu.Lock()
				n := got
				mu.Unlock()
				dropped := int(q.Stats.Dropped.Load())
				if n+dropped == total {
					t.Logf("delivered=%d aqm_dropped=%d", n, dropped)
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("delivered=%d aqm_dropped=%d of %d", n, dropped, total)
				}
				time.Sleep(5 * time.Millisecond)
			}
			mu.Lock()
			defer mu.Unlock()
			if bad != 0 {
				t.Fatalf("%d corrupted or misordered packets", bad)
			}
			seen, passed, _ := sv.rx.dec.Counters()
			t.Logf("early shards=%d blocks=%d", seen, passed)
			if passed == 0 && tcpopt.LossTolerant() && sniff.Supported() {
				t.Fatal("shard mode never engaged")
			}
			if passed > 0 && seen == 0 {
				t.Fatal("early path saw nothing")
			}
			q.Close()
			cl.Close()
			sv.Close()
		})
	}
}

func size(i uint32) int {
	switch {
	case i%997 == 0:
		return 65507
	case i%5 == 0:
		return 60
	default:
		return 1452
	}
}

func TestShardFeedbackLoop(t *testing.T) {
	tx := shardTx{peerEarly: true}
	tx.configure(0.01, 1448)
	base := tx.parity(20)
	if base == 0 || tx.mss != 1448 {
		t.Fatalf("parity=%d mss=%d", base, tx.mss)
	}
	p := wire.Ping{}
	for i := 0; i < 3; i++ { // 突发丢包：仍有块需要等重传
		p.Seen, p.Passed, p.Late = p.Seen+1000, p.Passed+100, p.Late+10
		tx.feedback(p)
	}
	if got := tx.parity(20); got != base+3 {
		t.Fatalf("parity=%d want %d", got, base+3)
	}
	for i := 0; i < 8; i++ {
		p.Seen, p.Passed = p.Seen+1000, p.Passed+100
		tx.feedback(p)
	}
	if got := tx.parity(20); got != base+2 {
		t.Fatalf("parity=%d want %d", got, base+2)
	}
	// 对端旁路读不到任何分片：冗余毫无用处，必须关闭
	p.Passed += 500
	tx.feedback(p)
	tx.configure(0.01, 1448)
	if tx.mss != 0 {
		t.Fatal("shards still enabled although the peer cannot see them")
	}
}
