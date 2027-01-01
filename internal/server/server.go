// Package server 实现 T2D 服务端：上/下行两组独立的 TCP lane <-> 后端 UDP。
package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"t2d/internal/coalesce"
	"t2d/internal/config"
	"t2d/internal/crypto"
	"t2d/internal/lane"
	"t2d/internal/logx"
	"t2d/internal/reorder"
	"t2d/internal/stats"
	"t2d/internal/tcpopt"
	"t2d/internal/tunnel"
	"t2d/internal/txq"
	"t2d/internal/udpio"
	"t2d/internal/wire"
)

// maxHandshakes 限制同时处于握手阶段的连接数，防止未认证连接耗尽资源。
const maxHandshakes = 256

// session 是某个客户端的一个 UDP 会话，对应一个独立的后端套接字。
type session struct {
	id   uint32
	conn *udpio.Conn
	flow *txq.Flow
	rx   *reorder.Buffer
	last atomic.Int64
}

// peer 是一个客户端进程。会话号只在 peer 内唯一，不同客户端互不影响。
type peer struct {
	id       [16]byte
	down     *tunnel.Sender
	up       *tunnel.Receiver
	mu       sync.RWMutex
	sessions map[uint32]*session
	closed   bool
	lanes    atomic.Int32
	idleAt   atomic.Int64 // 最近一条 lane 断开的时刻
}

func (p *peer) String() string { return fmt.Sprintf("%x", p.id[:4]) }

// Server 服务端结构
type Server struct {
	cfg       *config.Config
	upSuite   *crypto.Suite
	downSuite *crypto.Suite
	stats     *stats.Stats
	listeners []net.Listener
	hsSlots   chan struct{}
	hsErrs    logx.Limiter
	backErrs  logx.Limiter
	oversize  logx.Limiter

	mu     sync.Mutex
	peers  map[[16]byte]*peer
	conns  map[net.Conn]struct{}
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New 创建新的服务端实例
func New(cfg *config.Config) (*Server, error) {
	upSuite, err := crypto.NewSuite(crypto.Config{Type: crypto.CipherType(cfg.UpstreamCrypto.Type), Password: cfg.UpstreamCrypto.Password})
	if err != nil {
		return nil, fmt.Errorf("upstream_crypto: %w", err)
	}
	downSuite, err := crypto.NewSuite(crypto.Config{Type: crypto.CipherType(cfg.DownstreamCrypto.Type), Password: cfg.DownstreamCrypto.Password})
	if err != nil {
		return nil, fmt.Errorf("downstream_crypto: %w", err)
	}
	for name, v := range map[string]string{"upstream_port": cfg.UpstreamPort, "downstream_port": cfg.DownstreamPort, "backend_addr": cfg.BackendAddr} {
		if err := config.CheckAddr(name, v); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		cfg: cfg, upSuite: upSuite, downSuite: downSuite, stats: stats.New(),
		hsSlots: make(chan struct{}, maxHandshakes),
		peers:   map[[16]byte]*peer{}, conns: map[net.Conn]struct{}{},
		ctx: ctx, cancel: cancel,
	}, nil
}

// Start 启动服务端
func (s *Server) Start() error {
	if !tcpopt.LossTolerant() {
		logx.Warnf("BBR is unavailable on this host, requesting %d CUBIC lanes for downstream; run `modprobe tcp_bbr` for best performance on lossy links", config.FallbackLanes)
	}
	for _, l := range []struct {
		role wire.Role
		addr string
	}{{wire.RoleUpstream, s.cfg.UpstreamPort}, {wire.RoleDownstream, s.cfg.DownstreamPort}} {
		lc := net.ListenConfig{Control: tcpopt.Control(config.TCPBuffer()), KeepAlive: config.KeepAlive}
		// Go 1.24+ 的监听套接字默认使用 MPTCP，上面设置的多数 TCP 选项在其上不生效，也不会传给接受的连接。
		lc.SetMultipathTCP(false)
		ln, err := lc.Listen(s.ctx, config.ListenNetwork(l.addr), l.addr)
		if err != nil {
			_ = s.Stop()
			return fmt.Errorf("listen %s on %s: %w", l.role, l.addr, err)
		}
		s.listeners = append(s.listeners, ln)
		logx.Infof("Server listening for %s lanes on %s", l.role, ln.Addr())
		s.wg.Add(1)
		go s.accept(ln, l.role)
	}
	s.wg.Add(1)
	go s.housekeeping()
	return nil
}

// Stop 停止服务端
func (s *Server) Stop() error {
	logx.Infof("Shutting down server...")
	s.logStats()
	s.cancel()
	for _, ln := range s.listeners {
		ln.Close()
	}
	s.mu.Lock()
	for c := range s.conns {
		c.Close()
	}
	peers := make([]*peer, 0, len(s.peers))
	for id, p := range s.peers {
		peers = append(peers, p)
		delete(s.peers, id)
	}
	s.mu.Unlock()
	for _, p := range peers {
		s.closePeer(p)
	}
	s.wg.Wait()
	return nil
}

// ---------------------------------------------------------------- lane 接入

func (s *Server) accept(ln net.Listener, role wire.Role) {
	defer s.wg.Done()
	for {
		nc, err := ln.Accept()
		if err != nil {
			if s.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			s.hsErrs.Warnf("Accept on %s failed: %v", ln.Addr(), err)
			time.Sleep(50 * time.Millisecond) // 例如 EMFILE
			continue
		}
		s.mu.Lock()
		if s.ctx.Err() != nil {
			s.mu.Unlock()
			nc.Close()
			return
		}
		s.conns[nc] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.wg.Done()
			defer func() {
				nc.Close()
				s.mu.Lock()
				delete(s.conns, nc)
				s.mu.Unlock()
			}()
			s.serve(nc.(*net.TCPConn), role)
		}()
	}
}

func (s *Server) serve(nc *net.TCPConn, role wire.Role) {
	tcpopt.Apply(nc)
	select {
	case s.hsSlots <- struct{}{}:
	default:
		s.hsErrs.Warnf("Too many pending handshakes, rejecting %s", nc.RemoteAddr())
		return
	}
	suite, ack := s.upSuite, wire.HelloAck{}
	if role == wire.RoleDownstream {
		suite, ack.Lanes = s.downSuite, config.Lanes
		if !tcpopt.LossTolerant() {
			ack.Lanes = config.FallbackLanes
		}
	}
	conn, hello, err := lane.Server(nc, suite, role, ack, s.cfg.BufferSize)
	<-s.hsSlots
	if err != nil {
		if s.ctx.Err() == nil {
			s.hsErrs.Warnf("Rejected %s connection from %s: %v", role, nc.RemoteAddr(), err)
		}
		return
	}
	p := s.peerFor(hello.ClientID)
	if p == nil {
		return
	}
	logx.Infof("Client %s: %s lane %d connected from %s (cc=%s)", p, role, hello.Lane, nc.RemoteAddr(), conn.Congestion())
	if role == wire.RoleUpstream {
		err = p.up.Run(conn, func(kind wire.Kind, id uint32, items []reorder.Item) { s.onUpstream(p, kind, id, items) })
	} else {
		err = p.down.Run(conn)
	}
	p.idleAt.Store(time.Now().UnixNano())
	p.lanes.Add(-1)
	logx.Infof("Client %s: %s lane %d disconnected: %s", p, role, hello.Lane, tunnel.Describe(err))
}

// peerFor 返回客户端对应的 peer，并为调用方登记一条 lane。
func (s *Server) peerFor(id [16]byte) *peer {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil
	}
	p := s.peers[id]
	if p == nil {
		p = &peer{id: id, down: tunnel.NewSender(s.cfg.BufferSize), up: tunnel.NewReceiver(), sessions: map[uint32]*session{}}
		s.peers[id] = p
	}
	p.lanes.Add(1)
	return p
}

// ---------------------------------------------------------------- 上行：lane -> 后端

func (s *Server) onUpstream(p *peer, kind wire.Kind, id uint32, items []reorder.Item) {
	sess := s.sessionFor(p, id)
	if sess == nil {
		for i := range items {
			items[i].Ref.Release()
		}
		return
	}
	sess.last.Store(time.Now().UnixNano())
	if kind == wire.KindExpress {
		sess.rx.PushExpress(items)
	} else {
		sess.rx.Push(items)
	}
}

func (s *Server) sessionFor(p *peer, id uint32) *session {
	p.mu.RLock()
	sess := p.sessions[id]
	p.mu.RUnlock()
	if sess != nil {
		return sess
	}
	addr, err := net.ResolveUDPAddr("udp", s.cfg.BackendAddr) // 可能涉及 DNS，不持锁
	if err != nil {
		s.backErrs.Warnf("Failed to resolve backend address %s: %v", s.cfg.BackendAddr, err)
		s.stats.Errors.Add(1)
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if sess = p.sessions[id]; sess != nil || p.closed {
		return sess
	}
	conn, err := udpio.Dial(addr, config.UDPBuffer)
	if err != nil {
		s.backErrs.Warnf("Failed to dial backend %s: %v", addr, err)
		s.stats.Errors.Add(1)
		return nil
	}
	sess = &session{id: id, conn: conn, flow: txq.NewFlow(id)}
	sess.last.Store(time.Now().UnixNano())
	tx := conn.NewTx()
	sess.rx = reorder.New(func(pkts [][]byte) { s.toBackend(tx, pkts) }, &p.up.Hold, &p.up.Stats)
	p.sessions[id] = sess
	s.stats.ActiveSessions.Add(1)
	s.wg.Add(1)
	go s.readBackend(p, sess)
	logx.Infof("Client %s: new backend session %d to %s", p, id, addr)
	return sess
}

func (s *Server) toBackend(tx *udpio.Tx, pkts [][]byte) {
	n, err := tx.Send(pkts, netip.AddrPort{}, udpio.Local{})
	bytes := 0
	for _, p := range pkts {
		bytes += len(p)
	}
	s.stats.Sent(n, bytes)
	if err != nil && !udpio.IsClosed(err) {
		s.stats.Errors.Add(uint64(len(pkts) - n))
		s.backErrs.Warnf("Backend write failed: %v", err)
	}
}

// ---------------------------------------------------------------- 下行：后端 -> 队列

func (s *Server) readBackend(p *peer, sess *session) {
	defer s.wg.Done()
	rx := sess.conn.NewRx()
	batch := p.down.Queue.NewBatch()
	var reads coalesce.Reader
	for {
		packets, bytes := 0, 0
		_, err := rx.Read(func(b *udpio.Packet) {
			packets++
			bytes += len(b.Data)
			if len(b.Data) > s.cfg.MaxPacketSize {
				s.stats.Errors.Add(1)
				s.oversize.Warnf("Dropped %d-byte backend packet: exceeds max_packet_size=%d", len(b.Data), s.cfg.MaxPacketSize)
				return
			}
			batch.Add(sess.flow, b.Data, b.Owner)
		})
		batch.Commit()
		if packets > 0 {
			s.stats.Received(packets, bytes)
			sess.last.Store(time.Now().UnixNano())
		}
		if err == nil {
			reads.Pause(packets)
			continue
		}
		if udpio.IsClosed(err) {
			return
		}
		s.stats.Errors.Add(1)
		if errors.Is(err, syscall.ECONNREFUSED) {
			// 后端暂时没有监听（例如 WireGuard 正在重启）。保留会话，等它恢复即可。
			s.backErrs.Warnf("Backend %s refused the packet, is it running?", s.cfg.BackendAddr)
			continue
		}
		s.backErrs.Warnf("Backend read error: %v", err)
		time.Sleep(time.Millisecond) // 避免持续性错误造成空转
	}
}

// ---------------------------------------------------------------- 回收与统计

func (s *Server) closeSession(p *peer, sess *session) {
	sess.conn.Close()
	p.down.Queue.CloseFlow(sess.flow)
	sess.rx.Close()
	s.stats.ActiveSessions.Add(-1)
	logx.Infof("Client %s: backend session %d closed", p, sess.id)
}

func (s *Server) closePeer(p *peer) {
	p.mu.Lock()
	p.closed = true
	sessions := p.sessions
	p.sessions = map[uint32]*session{}
	p.mu.Unlock()
	for _, sess := range sessions {
		s.closeSession(p, sess)
	}
	p.down.Queue.Close()
}

func (s *Server) housekeeping() {
	defer s.wg.Done()
	cleanup := time.NewTicker(config.CleanupInterval)
	defer cleanup.Stop()
	report := time.NewTicker(config.StatsInterval)
	defer report.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-cleanup.C:
			s.expire()
		case <-report.C:
			s.logStats()
		}
	}
}

func (s *Server) expire() {
	deadline := time.Now().Add(-time.Duration(s.cfg.SessionTimeout) * time.Second).UnixNano()
	var gone, alive []*peer
	s.mu.Lock()
	for id, p := range s.peers {
		if p.lanes.Load() == 0 && p.idleAt.Load() < deadline {
			delete(s.peers, id)
			gone = append(gone, p)
		} else {
			alive = append(alive, p)
		}
	}
	s.mu.Unlock()
	for _, p := range gone {
		s.closePeer(p)
		logx.Infof("Client %s: removed after being offline for %ds", p, s.cfg.SessionTimeout)
	}
	for _, p := range alive {
		var expired []*session
		p.mu.Lock()
		for id, sess := range p.sessions {
			if sess.last.Load() < deadline {
				delete(p.sessions, id)
				expired = append(expired, sess)
			}
		}
		p.mu.Unlock()
		for _, sess := range expired {
			s.closeSession(p, sess)
		}
	}
}

func (s *Server) logStats() {
	st := s.stats
	s.mu.Lock()
	peers := make([]*peer, 0, len(s.peers))
	for _, p := range s.peers {
		peers = append(peers, p)
	}
	s.mu.Unlock()
	logx.Infof("[STATS] Server - Clients: %d, Sessions: %d, Sent: %d bytes/%d packets, Received: %d bytes/%d packets, Errors: %d, Uptime: %v",
		len(peers), st.ActiveSessions.Load(), st.BytesSent.Load(), st.PacketsSent.Load(), st.BytesReceived.Load(), st.PacketsReceived.Load(),
		st.Errors.Load(), st.Uptime())
	for _, p := range peers {
		rtt, retrans, segs := p.down.Snapshot()
		logx.Infof("[STATS] Client %s - Lanes: %d, Downstream: rtt=%v retrans=%d/%d aqm_drop=%d dup=%d reinject=%d; Upstream: hold=%v dedup=%d late=%d skipped=%d",
			p, p.lanes.Load(), rtt.Round(100*time.Microsecond), retrans, segs, p.down.Queue.Stats.Dropped.Load(), p.down.Queue.Stats.Duplicated.Load(), p.down.Queue.Stats.Reinjected.Load(),
			time.Duration(p.up.Hold.Load()).Round(time.Millisecond), p.up.Stats.Duplicates.Load(), p.up.Stats.Late.Load(), p.up.Stats.Skipped.Load())
	}
}
