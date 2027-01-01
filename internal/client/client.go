// Package client 实现 T2D 客户端：本地 UDP <-> 上/下行两组独立的 TCP lane。
package client

import (
	"context"
	"crypto/rand"
	"fmt"
	mrand "math/rand/v2"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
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

// session 对应一个本地 UDP 对端（通常是一个 WireGuard 接口）。
type session struct {
	id   uint32
	addr netip.AddrPort
	flow *txq.Flow
	rx   *reorder.Buffer
	last atomic.Int64
	// local 是对端访问本机时使用的地址，回包必须从它发出。
	local atomic.Pointer[udpio.Local]
	dead  atomic.Bool // 已过期；读协程据此放弃缓存的指针
}

// Client 客户端结构
type Client struct {
	cfg        *config.Config
	id         [16]byte
	upSuite    *crypto.Suite
	downSuite  *crypto.Suite
	udp        *udpio.Conn
	up         *tunnel.Sender
	down       *tunnel.Receiver
	stats      *stats.Stats
	readErrs   logx.Limiter
	oversize   logx.Limiter
	writeErrs  logx.Limiter
	mu         sync.RWMutex
	byAddr     map[netip.AddrPort]*session
	byID       map[uint32]*session
	nextID     uint32
	downLanes  int
	conns      map[*lane.Conn]struct{}
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	connectedN [2]atomic.Int32
}

// New 创建新的客户端实例
func New(cfg *config.Config) (*Client, error) {
	upSuite, err := crypto.NewSuite(crypto.Config{Type: crypto.CipherType(cfg.UpstreamCrypto.Type), Password: cfg.UpstreamCrypto.Password})
	if err != nil {
		return nil, fmt.Errorf("upstream_crypto: %w", err)
	}
	downSuite, err := crypto.NewSuite(crypto.Config{Type: crypto.CipherType(cfg.DownstreamCrypto.Type), Password: cfg.DownstreamCrypto.Password})
	if err != nil {
		return nil, fmt.Errorf("downstream_crypto: %w", err)
	}
	for name, v := range map[string]string{"listen_addr": cfg.ListenAddr, "server_upstream": cfg.ServerUpstream, "server_downstream": cfg.ServerDownstream} {
		if err := config.CheckAddr(name, v); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &Client{
		cfg: cfg, upSuite: upSuite, downSuite: downSuite,
		up: tunnel.NewSender(cfg.BufferSize), down: tunnel.NewReceiver(), stats: stats.New(),
		byAddr: map[netip.AddrPort]*session{}, byID: map[uint32]*session{}, conns: map[*lane.Conn]struct{}{},
		ctx: ctx, cancel: cancel,
	}
	if _, err := rand.Read(c.id[:]); err != nil {
		cancel()
		return nil, err
	}
	return c, nil
}

// Start 启动客户端
func (c *Client) Start() error {
	addr, err := net.ResolveUDPAddr("udp", c.cfg.ListenAddr)
	if err != nil {
		return err
	}
	if c.udp, err = udpio.Listen(addr, config.UDPBuffer); err != nil {
		return err
	}
	logx.Infof("Client listening on UDP %s (gro=%v gso=%v)", c.cfg.ListenAddr, c.udp.GRO(), c.udp.GSO())

	upLanes := config.Lanes
	if !tcpopt.LossTolerant() {
		upLanes = config.FallbackLanes
		logx.Warnf("BBR is unavailable on this host, using %d CUBIC lanes for upstream; run `modprobe tcp_bbr` for best performance on lossy links", upLanes)
	}
	for i := 0; i < upLanes; i++ {
		c.goLane(wire.RoleUpstream, i)
	}
	c.ensureDownLanes(config.Lanes)

	c.wg.Add(2)
	go c.readUDP()
	go c.housekeeping()
	return nil
}

// Stop 停止客户端
func (c *Client) Stop() error {
	logx.Infof("Shutting down client...")
	c.logStats()
	c.cancel()
	c.up.Queue.Close()
	if c.udp != nil {
		c.udp.Close()
	}
	c.mu.Lock()
	for conn := range c.conns {
		go conn.Close()
	}
	c.mu.Unlock()
	c.wg.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.byID {
		s.rx.Close()
	}
	return nil
}

// ---------------------------------------------------------------- lane 管理

func (c *Client) goLane(role wire.Role, id int) {
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.maintainLane(role, id)
	}()
}

// ensureDownLanes 保证至少有 n 条下行 lane；服务端在握手应答中告知它需要的数量。
func (c *Client) ensureDownLanes(n int) {
	n = min(n, config.MaxLanes)
	c.mu.Lock()
	from := c.downLanes
	c.downLanes = max(from, n)
	c.mu.Unlock()
	for i := from; i < n; i++ {
		c.goLane(wire.RoleDownstream, i)
	}
}

func (c *Client) maintainLane(role wire.Role, id int) {
	addr, suite := c.cfg.ServerUpstream, c.upSuite
	if role == wire.RoleDownstream {
		addr, suite = c.cfg.ServerDownstream, c.downSuite
	}
	for attempt := 0; c.ctx.Err() == nil; {
		started := time.Now()
		conn, ack, err := c.connect(addr, suite, role, id)
		if err != nil {
			if c.ctx.Err() != nil {
				return
			}
			delay := c.reconnectDelay(attempt)
			attempt++
			logx.Errorf("Failed to connect %s lane %d to %s: %v; retrying in %v", role, id, addr, err, delay.Round(time.Millisecond))
			if !c.sleep(delay) {
				return
			}
			continue
		}
		logx.Infof("Connected %s lane %d to %s (cc=%s)", role, id, conn.RemoteAddr(), conn.Congestion())
		if role == wire.RoleDownstream && int(ack.Lanes) > 0 {
			c.ensureDownLanes(int(ack.Lanes))
		}
		err = c.runLane(role, conn)
		if c.ctx.Err() != nil {
			return
		}
		logx.Warnf("%s lane %d disconnected: %s", role, id, tunnel.Describe(err))
		if time.Since(started) > 5*time.Second {
			attempt = 0 // 连接曾稳定工作，立即重连
			continue
		}
		if !c.sleep(c.reconnectDelay(attempt)) {
			return
		}
		attempt++
	}
}

func (c *Client) connect(addr string, suite *crypto.Suite, role wire.Role, id int) (*lane.Conn, *wire.HelloAck, error) {
	d := net.Dialer{
		Timeout: config.DialTimeout, KeepAlive: config.KeepAlive, Control: tcpopt.Control(config.TCPBuffer()),
		// 域名同时有 IPv6 与 IPv4 地址时优先前者，不通再换。默认只等 300ms，
		// 在高时延或有丢包的链路上会让同一方向的 lane 随机散落到两个地址族。
		FallbackDelay: config.FamilyFallback,
	}
	d.SetMultipathTCP(false)
	nc, err := d.DialContext(c.ctx, "tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	stop := context.AfterFunc(c.ctx, func() { nc.Close() })
	defer stop()
	conn, ack, err := lane.Client(nc.(*net.TCPConn), suite, wire.Hello{Role: role, Lane: uint16(id), ClientID: c.id}, c.cfg.BufferSize)
	if err != nil {
		nc.Close()
		return nil, nil, err
	}
	return conn, ack, nil
}

func (c *Client) runLane(role wire.Role, conn *lane.Conn) error {
	c.mu.Lock()
	c.conns[conn] = struct{}{}
	c.mu.Unlock()
	if c.ctx.Err() != nil {
		conn.Close()
	}
	c.connectedN[role-1].Add(1)
	defer func() {
		c.connectedN[role-1].Add(-1)
		c.mu.Lock()
		delete(c.conns, conn)
		c.mu.Unlock()
	}()
	if role == wire.RoleUpstream {
		return c.up.Run(conn)
	}
	return c.down.Run(conn, c.onDownstream)
}

func (c *Client) reconnectDelay(attempt int) time.Duration {
	delay := time.Duration(c.cfg.ReconnectInterval) * time.Second
	limit := time.Duration(c.cfg.ReconnectMaxInterval) * time.Second
	for i := 0; i < attempt && delay < limit; i++ {
		delay *= 2
	}
	delay = min(delay, limit)
	if j := c.cfg.ReconnectJitterMs; j > 0 {
		delay += mrand.N(time.Duration(j)*time.Millisecond + 1)
	}
	return delay
}

func (c *Client) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-c.ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// ---------------------------------------------------------------- 上行：UDP -> 队列

func (c *Client) readUDP() {
	defer c.wg.Done()
	rx := c.udp.NewRx()
	batch := c.up.Queue.NewBatch()
	var (
		last           *session
		lastFrom       netip.AddrPort
		packets, bytes int
		reads          coalesce.Reader
	)
	for {
		now := time.Now().UnixNano()
		packets, bytes = 0, 0
		_, err := rx.Read(func(p *udpio.Packet) {
			packets++
			bytes += len(p.Data)
			if len(p.Data) > c.cfg.MaxPacketSize {
				c.stats.Errors.Add(1)
				c.oversize.Warnf("Dropped %d-byte UDP packet from %s: exceeds max_packet_size=%d", len(p.Data), p.From, c.cfg.MaxPacketSize)
				return
			}
			if last == nil || p.From != lastFrom || last.dead.Load() {
				last, lastFrom = c.sessionFor(p.From), p.From
			}
			if l := last.local.Load(); l == nil || *l != p.Local {
				local := p.Local
				last.local.Store(&local)
			}
			batch.Add(last.flow, p.Data, p.Owner)
			last.last.Store(now)
		})
		batch.Commit()
		if packets > 0 {
			c.stats.Received(packets, bytes)
			reads.Pause(packets)
		}
		if err != nil {
			if c.ctx.Err() != nil || udpio.IsClosed(err) {
				return
			}
			c.stats.Errors.Add(1)
			c.readErrs.Warnf("UDP read error: %v", err)
			time.Sleep(time.Millisecond) // 避免持续性错误造成空转
		}
	}
}

func (c *Client) sessionFor(addr netip.AddrPort) *session {
	c.mu.RLock()
	s := c.byAddr[addr]
	c.mu.RUnlock()
	if s != nil {
		return s
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if s = c.byAddr[addr]; s != nil {
		return s
	}
	c.nextID++
	s = &session{id: c.nextID, addr: addr, flow: txq.NewFlow(c.nextID)}
	s.last.Store(time.Now().UnixNano())
	tx := c.udp.NewTx()
	s.rx = reorder.New(func(pkts [][]byte) { c.deliver(s, tx, pkts) }, &c.down.Hold, &c.down.Stats)
	c.byAddr[addr], c.byID[s.id] = s, s
	c.stats.ActiveSessions.Add(1)
	logx.Infof("New UDP session %d from %s", s.id, addr)
	return s
}

// ---------------------------------------------------------------- 下行：lane -> UDP

func (c *Client) onDownstream(kind wire.Kind, id uint32, items []reorder.Item) {
	c.mu.RLock()
	s := c.byID[id]
	c.mu.RUnlock()
	if s == nil {
		for i := range items {
			items[i].Ref.Release()
		}
		return
	}
	if kind == wire.KindExpress {
		s.rx.PushExpress(items)
	} else {
		s.rx.Push(items)
	}
}

func (c *Client) deliver(s *session, tx *udpio.Tx, pkts [][]byte) {
	var local udpio.Local
	if l := s.local.Load(); l != nil {
		local = *l
	}
	n, err := tx.Send(pkts, s.addr, local)
	bytes := 0
	for _, p := range pkts {
		bytes += len(p)
	}
	c.stats.Sent(n, bytes)
	if err != nil && !udpio.IsClosed(err) {
		c.stats.Errors.Add(uint64(len(pkts) - n))
		c.writeErrs.Warnf("UDP write to %s failed: %v", s.addr, err)
	}
	s.last.Store(time.Now().UnixNano())
}

// ---------------------------------------------------------------- 周期任务

func (c *Client) housekeeping() {
	defer c.wg.Done()
	cleanup := time.NewTicker(config.CleanupInterval)
	defer cleanup.Stop()
	report := time.NewTicker(config.StatsInterval)
	defer report.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-cleanup.C:
			c.expireSessions()
		case <-report.C:
			c.logStats()
		}
	}
}

func (c *Client) expireSessions() {
	deadline := time.Now().Add(-time.Duration(c.cfg.SessionTimeout) * time.Second).UnixNano()
	var expired []*session
	c.mu.Lock()
	for id, s := range c.byID {
		if s.last.Load() < deadline {
			s.dead.Store(true)
			delete(c.byID, id)
			delete(c.byAddr, s.addr)
			expired = append(expired, s)
		}
	}
	c.mu.Unlock()
	for _, s := range expired {
		c.up.Queue.CloseFlow(s.flow)
		s.rx.Close()
		c.stats.ActiveSessions.Add(-1)
		logx.Infof("Cleaning up expired session %d", s.id)
	}
}

func (c *Client) logStats() {
	st := c.stats
	rtt, retrans, segs := c.up.Snapshot()
	logx.Infof("[STATS] Client - Sessions: %d, Lanes: %d up/%d down, Sent: %d bytes/%d packets, Received: %d bytes/%d packets, Errors: %d, Uptime: %v",
		st.ActiveSessions.Load(), c.connectedN[0].Load(), c.connectedN[1].Load(),
		st.BytesSent.Load(), st.PacketsSent.Load(), st.BytesReceived.Load(), st.PacketsReceived.Load(), st.Errors.Load(), st.Uptime())
	logx.Infof("[STATS] Client - Upstream: rtt=%v retrans=%d/%d aqm_drop=%d dup=%d reinject=%d; Downstream: hold=%v dedup=%d late=%d skipped=%d",
		rtt.Round(100*time.Microsecond), retrans, segs, c.up.Queue.Stats.Dropped.Load(), c.up.Queue.Stats.Duplicated.Load(), c.up.Queue.Stats.Reinjected.Load(),
		time.Duration(c.down.Hold.Load()).Round(time.Millisecond), c.down.Stats.Duplicates.Load(), c.down.Stats.Late.Load(), c.down.Stats.Skipped.Load())
}
