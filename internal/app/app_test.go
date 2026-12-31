package app

import (
	"bytes"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"t2d/internal/config"
)

func freePort(t *testing.T, network string) int {
	t.Helper()
	if network == "udp" {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return c.LocalAddr().(*net.UDPAddr).Port
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

type env struct {
	t              *testing.T
	client, server config.Config
	backend        *net.UDPConn
}

// newEnv 启动一个回显后端；回显内容前加上来源端口，用于验证会话隔离。
func newEnv(t *testing.T, up, down config.CryptoConfig) *env {
	t.Helper()
	b, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	go func() {
		buf := make([]byte, 65536)
		for {
			n, from, err := b.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			_, _ = b.WriteToUDPAddrPort(buf[:n], from)
		}
	}()
	upPort, downPort := freePort(t, "tcp"), freePort(t, "tcp")
	base := config.Config{ReconnectInterval: 1, ReconnectMaxInterval: 1, SessionTimeout: 300, BufferSize: 4 << 20, MaxPacketSize: 65536, LogLevel: "error", UpstreamCrypto: up, DownstreamCrypto: down}
	e := &env{t: t, client: base, server: base, backend: b}
	e.server.Mode, e.server.BackendAddr = "server", b.LocalAddr().String()
	e.server.UpstreamPort, e.server.DownstreamPort = fmt.Sprintf("127.0.0.1:%d", upPort), fmt.Sprintf("127.0.0.1:%d", downPort)
	e.client.Mode, e.client.ListenAddr = "client", fmt.Sprintf("127.0.0.1:%d", freePort(t, "udp"))
	e.client.ServerUpstream, e.client.ServerDownstream = e.server.UpstreamPort, e.server.DownstreamPort
	return e
}

func (e *env) start(cfg config.Config) App {
	e.t.Helper()
	a, err := New(&cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := a.Start(); err != nil {
		e.t.Fatal(err)
	}
	return a
}

func dialUDP(t *testing.T, addr string) *net.UDPConn {
	t.Helper()
	c, err := net.Dial("udp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c.(*net.UDPConn)
}

// roundTrip 反复发送直到收到同样内容的回显，返回是否在期限内成功。
func roundTrip(c *net.UDPConn, payload []byte, limit time.Duration) bool {
	buf := make([]byte, 65536)
	for end := time.Now().Add(limit); time.Now().Before(end); {
		_, _ = c.Write(payload)
		_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		for {
			n, err := c.Read(buf)
			if err != nil {
				break
			}
			if bytes.Equal(buf[:n], payload) {
				return true
			}
		}
	}
	return false
}

func TestEndToEndAllCiphers(t *testing.T) {
	pw := "p@ss"
	for _, typ := range []string{"none", "xor", "aes-128-gcm", "aes-256-gcm", "chacha20-poly1305", "xchacha20-poly1305"} {
		t.Run(typ, func(t *testing.T) {
			e := newEnv(t, config.CryptoConfig{Type: typ, Password: pw}, config.CryptoConfig{Type: typ, Password: pw + "2"})
			defer e.start(e.server).Stop()
			defer e.start(e.client).Stop()
			c := dialUDP(t, e.client.ListenAddr)
			for _, size := range []int{1, 32, 1452, 9000, 65507} {
				if !roundTrip(c, bytes.Repeat([]byte{byte(size)}, size), 10*time.Second) {
					t.Fatalf("no echo for %d-byte packet", size)
				}
			}
		})
	}
}

// 上下行可以使用不同算法、不同密码（项目核心设计）。
func TestDirectionalCrypto(t *testing.T) {
	e := newEnv(t, config.CryptoConfig{Type: "aes-256-gcm", Password: "up"}, config.CryptoConfig{Type: "none"})
	defer e.start(e.server).Stop()
	defer e.start(e.client).Stop()
	if !roundTrip(dialUDP(t, e.client.ListenAddr), []byte("asymmetric"), 10*time.Second) {
		t.Fatal("no echo")
	}
}

// 多个客户端、每个客户端多个会话同时使用同一服务端，互不串扰。
func TestMultipleClientsAreIsolated(t *testing.T) {
	e := newEnv(t, config.CryptoConfig{Type: "none"}, config.CryptoConfig{Type: "none"})
	defer e.start(e.server).Stop()
	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for cl := 0; cl < 3; cl++ {
		cfg := e.client
		cfg.ListenAddr = fmt.Sprintf("127.0.0.1:%d", freePort(t, "udp"))
		defer e.start(cfg).Stop()
		for s := 0; s < 4; s++ {
			c := dialUDP(t, cfg.ListenAddr)
			mine := fmt.Sprintf("client%d-session%d-", cl, s)
			wg.Add(1)
			go func() {
				defer wg.Done()
				if !roundTrip(c, []byte(mine+"hello"), 10*time.Second) {
					errs <- mine + ": no echo"
					return
				}
				buf := make([]byte, 2048)
				for i := 0; i < 300; i++ {
					_, _ = fmt.Fprintf(c, "%s%d", mine, i)
					_ = c.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
					if n, err := c.Read(buf); err == nil && !bytes.HasPrefix(buf[:n], []byte(mine)) {
						errs <- fmt.Sprintf("%s received foreign packet %q", mine, buf[:n])
						return
					}
				}
			}()
		}
	}
	wg.Wait()
	close(errs)
	for m := range errs {
		t.Error(m)
	}
}

// 服务端或客户端重启后，业务无需干预即可恢复。
func TestRecoversFromRestarts(t *testing.T) {
	e := newEnv(t, config.CryptoConfig{Type: "aes-128-gcm", Password: "x"}, config.CryptoConfig{Type: "aes-128-gcm", Password: "y"})
	srv, cli := e.start(e.server), e.start(e.client)
	c := dialUDP(t, e.client.ListenAddr)
	for i := 0; i < 50; i++ {
		if !roundTrip(c, []byte(fmt.Sprintf("warm-%d", i)), 10*time.Second) {
			t.Fatal("no echo before restart")
		}
	}
	_ = srv.Stop()
	srv = e.start(e.server)
	if !roundTrip(c, []byte("after server restart"), 15*time.Second) {
		t.Fatal("did not recover from server restart")
	}
	_ = cli.Stop()
	cli = e.start(e.client)
	if !roundTrip(c, []byte("after client restart"), 15*time.Second) {
		t.Fatal("did not recover from client restart")
	}
	_ = cli.Stop()
	_ = srv.Stop()
}

func TestConfigErrorsSurfaceAtStartup(t *testing.T) {
	bad := []config.Config{
		{Mode: "proxy"},
		{Mode: "client", ListenAddr: "127.0.0.1:0", ServerUpstream: "x:1"},
		{Mode: "server", UpstreamPort: ":1", DownstreamPort: ":2"},
		{Mode: "server", UpstreamPort: ":1", DownstreamPort: ":2", BackendAddr: "x:1", UpstreamCrypto: config.CryptoConfig{Type: "aes-256-gcm"}, DownstreamCrypto: config.CryptoConfig{Type: "none"}},
	}
	for i, cfg := range bad {
		if _, err := New(&cfg); err == nil {
			t.Errorf("config %d accepted", i)
		}
	}
	e := newEnv(t, config.CryptoConfig{Type: "none"}, config.CryptoConfig{Type: "none"})
	defer e.start(e.server).Stop()
	second, err := New(&e.server)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Start(); err == nil {
		t.Fatal("port conflict not reported by Start")
	}
}
