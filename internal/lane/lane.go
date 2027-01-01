// Package lane 实现单条外层 TCP 连接：握手、记录加解密、发送循环与接收循环。
//
// 一条 lane 只在一个方向上承载业务数据（上行或下行），反方向仅有保活帧，
// 这保持了 T2D “上下行是两条独立链路”的核心设计。
package lane

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"t2d/internal/bufpool"
	"t2d/internal/cpuload"
	"t2d/internal/crypto"
	"t2d/internal/fec"
	"t2d/internal/reorder"
	"t2d/internal/sniff"
	"t2d/internal/tcpopt"
	"t2d/internal/txq"
	"t2d/internal/wire"
)

const (
	handshakeTimeout = 10 * time.Second
	idlePing         = 5 * time.Second  // 空闲时的保活间隔
	busyPing         = time.Second      // 有数据时捎带 RTT 的间隔
	peerTimeout      = 20 * time.Second // 超过该时间没有收到任何数据即判定对端失联
	tuneInterval     = 50 * time.Millisecond

	recordTarget = 16 << 10  // 单条记录的目标明文长度
	readChunk    = 256 << 10 // 单次 read 的最大长度
	minUnsent    = 4 << 10
	maxUnsent    = 1 << 20
	maxQuantum   = 128 << 10
	// unsentWindow 是内核中允许积压的未发送数据（按发送速率折算）。快速通道的小包也要排在它后面，
	// 因此它直接就是链路跑满时小包多出的时延。
	unsentWindow = 2 * time.Millisecond
	// 基于丢包的拥塞控制只有把窗口真正用满才会增窗，需要更多积压
	unsentWindowLoss = 8 * time.Millisecond

	wanRTT      = 2 * time.Millisecond // RTT 高于此值才值得为拥塞窗口余量做额外检查
	minRoomPoll = time.Millisecond     // 拥塞窗口已满时的重查间隔，按 RTT/32 缩放
	maxRoomPoll = 4 * time.Millisecond
	relaxTime   = 4 * time.Millisecond // 旁路正常时按序路径的读取间隔
	gatherTime  = 3 * time.Millisecond // 分片模式下的最长聚批时间
)

// ErrLegacyPeer 表示对端运行的是旧版协议。
var ErrLegacyPeer = errors.New("peer speaks legacy T2D protocol v1, upgrade both ends to the same version")

// Conn 是一条完成握手的 lane。
type Conn struct {
	nc   *net.TCPConn
	rc   syscall.RawConn
	seal *crypto.Cipher
	open *crypto.Cipher

	accepted bool // 由监听端接受的连接

	rbuf []byte
	r, w int
	wbuf []byte

	peerRTT atomic.Int64 // 对端（发送方）上报的 RTT
	drained bool         // 最近一次读取已取空内核缓冲

	quantum int
	unsent  int
	pace    uint64
	slot    atomic.Pointer[txq.Slot]
	// probesRTT 表示该连接使用 BBR，会周期性地把拥塞窗口压到最低。
	probesRTT bool
	lastTune  time.Time
	lastPing  time.Time
	info      tcpopt.Info

	closeOnce sync.Once
	closeMu   sync.Mutex
	closed    bool
	onClose   []func()

	tx shardTx // 分片发送状态
	rx shardRx // 分片接收状态

	BytesIn, BytesOut atomic.Uint64
}

func newConn(nc *net.TCPConn, readBuffer int) (*Conn, error) {
	rc, err := nc.SyscallConn()
	if err != nil {
		return nil, err
	}
	size := max(readBuffer, wire.RecordHeader+wire.MaxRecord)
	return &Conn{nc: nc, rc: rc, rbuf: make([]byte, size), quantum: 64 << 10}, nil
}

// Congestion 返回该连接实际使用的拥塞控制算法。
func (c *Conn) Congestion() string { return tcpopt.Congestion(c.rc) }

// RemoteAddr 返回对端地址。
func (c *Conn) RemoteAddr() net.Addr { return c.nc.RemoteAddr() }

// Close 关闭连接，并唤醒阻塞在队列上的发送循环。
func (c *Conn) Close() {
	c.closeOnce.Do(func() {
		c.nc.Close()
		c.closeMu.Lock()
		c.closed = true
		fs := c.onClose
		c.closeMu.Unlock()
		for _, f := range fs {
			f()
		}
	})
}

// addOnClose 登记连接关闭时的回调；若已关闭则立即执行。
func (c *Conn) addOnClose(f func()) {
	c.closeMu.Lock()
	closed := c.closed
	if !closed {
		c.onClose = append(c.onClose, f)
	}
	c.closeMu.Unlock()
	if closed {
		f()
	}
}

// ---------------------------------------------------------------- 握手

func exchangeSalt(nc *net.TCPConn) (local, remote []byte, err error) {
	buf := make([]byte, 2*crypto.SaltSize)
	local, remote = buf[:crypto.SaltSize], buf[crypto.SaltSize:]
	if _, err = rand.Read(local); err != nil {
		return nil, nil, err
	}
	if _, err = nc.Write(local); err != nil {
		return nil, nil, err
	}
	if _, err = io.ReadFull(nc, remote[:4]); err != nil {
		return nil, nil, err
	}
	if string(remote[:4]) == "TCPP" {
		return nil, nil, ErrLegacyPeer
	}
	_, err = io.ReadFull(nc, remote[4:])
	return local, remote, err
}

func (c *Conn) derive(suite *crypto.Suite, role wire.Role, clientSalt, serverSalt []byte, isClient bool) error {
	salt := append(append(make([]byte, 0, 2*crypto.SaltSize), clientSalt...), serverSalt...)
	c2s, err := suite.Session(salt, role.String()+" c2s")
	if err != nil {
		return err
	}
	s2c, err := suite.Session(salt, role.String()+" s2c")
	if err != nil {
		return err
	}
	kc2s, err := suite.ShardKey(salt, role.String()+" c2s")
	if err != nil {
		return err
	}
	ks2c, err := suite.ShardKey(salt, role.String()+" s2c")
	if err != nil {
		return err
	}
	if !isClient {
		c2s, s2c, kc2s, ks2c = s2c, c2s, ks2c, kc2s
	}
	c.accepted = !isClient
	c.seal, c.open = c2s, s2c
	c.tx.enc = fec.NewEncoder(kc2s)
	c.rx.key, c.rx.dec = ks2c, fec.NewDecoder(ks2c)
	return nil
}

func localCaps() uint8 {
	if sniff.Supported() {
		return wire.CapEarly
	}
	return 0
}

// Client 以客户端身份完成握手。
func Client(nc *net.TCPConn, suite *crypto.Suite, hello wire.Hello, readBuffer int) (*Conn, *wire.HelloAck, error) {
	c, err := newConn(nc, readBuffer)
	if err != nil {
		return nil, nil, err
	}
	_ = nc.SetDeadline(time.Now().Add(handshakeTimeout))
	local, remote, err := exchangeSalt(nc)
	if err != nil {
		return nil, nil, fmt.Errorf("handshake: %w (is the server running the same T2D version?)", err)
	}
	if err := c.derive(suite, hello.Role, local, remote, true); err != nil {
		return nil, nil, err
	}
	hello.Caps = localCaps()
	if err := c.writeControl(wire.KindHello, hello.Marshal()); err != nil {
		return nil, nil, fmt.Errorf("handshake: %w", err)
	}
	payload, err := c.readControl(wire.KindHelloAck)
	if err != nil {
		return nil, nil, fmt.Errorf("handshake rejected (check that %s_crypto type and password match on both ends): %w", hello.Role, err)
	}
	ack, err := wire.ParseHelloAck(payload)
	if err != nil {
		return nil, nil, fmt.Errorf("handshake: %w", err)
	}
	c.tx.peerEarly = tcpopt.CanAlign && ack.Caps&wire.CapEarly != 0
	_ = nc.SetDeadline(time.Time{})
	return c, ack, nil
}

// Server 以服务端身份完成握手；role 由监听端口决定。
func Server(nc *net.TCPConn, suite *crypto.Suite, role wire.Role, ack wire.HelloAck, readBuffer int) (*Conn, *wire.Hello, error) {
	c, err := newConn(nc, readBuffer)
	if err != nil {
		return nil, nil, err
	}
	_ = nc.SetDeadline(time.Now().Add(handshakeTimeout))
	local, remote, err := exchangeSalt(nc)
	if err != nil {
		return nil, nil, fmt.Errorf("handshake: %w", err)
	}
	if err := c.derive(suite, role, remote, local, false); err != nil {
		return nil, nil, err
	}
	payload, err := c.readControl(wire.KindHello)
	if err != nil {
		return nil, nil, fmt.Errorf("handshake failed (check that %s_crypto type and password match on both ends): %w", role, err)
	}
	hello, err := wire.ParseHello(payload)
	if err != nil {
		return nil, nil, fmt.Errorf("handshake: %w", err)
	}
	if hello.Role != role {
		return nil, nil, fmt.Errorf("client opened a %s lane on the %s port (server_upstream/server_downstream swapped?)", hello.Role, role)
	}
	ack.Caps = localCaps()
	c.tx.peerEarly = tcpopt.CanAlign && hello.Caps&wire.CapEarly != 0
	if err := c.writeControl(wire.KindHelloAck, ack.Marshal()); err != nil {
		return nil, nil, fmt.Errorf("handshake: %w", err)
	}
	_ = nc.SetDeadline(time.Time{})
	return c, hello, nil
}

func (c *Conn) writeControl(kind wire.Kind, payload []byte) error {
	c.wbuf = c.reserve(wire.RecordHeader + wire.FrameHeader + len(payload) + c.seal.Overhead())
	buf := wire.AppendFrame(c.wbuf[:wire.RecordHeader], kind, 0, 0, payload)
	return c.write(c.sealRecord(buf, 0))
}

func (c *Conn) readControl(want wire.Kind) ([]byte, error) {
	for {
		plain, err := c.nextRecord()
		if err != nil {
			return nil, err
		}
		if plain != nil {
			f, _, err := wire.NextFrame(plain)
			if err != nil {
				return nil, err
			}
			if f.Kind != want {
				return nil, fmt.Errorf("unexpected frame kind %d", f.Kind)
			}
			return f.Payload, nil
		}
		if err := c.fill(); err != nil {
			return nil, err
		}
	}
}

// ---------------------------------------------------------------- 接收

// fill 读入更多字节。
func (c *Conn) fill() error {
	// 剩余数据总是搬回开头（最多一条不完整的记录）：在整个大缓冲里向后推进会不断触碰冷内存，
	// 万兆下由此产生的缓存未命中远比这点复制昂贵。
	if c.r > 0 {
		c.w = copy(c.rbuf, c.rbuf[c.r:c.w])
		c.r = 0
	}
	room := min(len(c.rbuf)-c.w, readChunk)
	n, err := c.nc.Read(c.rbuf[c.w : c.w+room])
	c.drained = n < room // 读满说明内核里还有积压，不能歇
	c.w += n
	c.BytesIn.Add(uint64(n))
	if n > 0 {
		return nil
	}
	if err == nil {
		err = io.ErrNoProgress
	}
	return err
}

// nextRecord 解密缓冲中的下一条完整记录；数据不足时返回 nil, nil。仅用于握手。
func (c *Conn) nextRecord() ([]byte, error) {
	b := c.rbuf[c.r:c.w]
	if len(b) < wire.RecordHeader {
		return nil, nil
	}
	n, err := wire.ParseRecordHeader(b)
	if err != nil {
		return nil, err
	}
	end := wire.RecordHeader + n
	if len(b) < end {
		return nil, nil
	}
	plain, err := c.open.Open(make([]byte, n), b[wire.RecordHeader:end], b[:wire.RecordHeader])
	if err != nil {
		return nil, err
	}
	c.r += end
	return plain, nil
}

// Receiver 处理接收到的内容。Data 可能被按序与旁路两个协程并发调用。
type Receiver struct {
	// Data 处理同一会话的一批数据，接管各 Item 的引用。
	Data func(kind wire.Kind, session uint32, items []reorder.Item)
	// RTT 处理对端上报的链路 RTT。
	RTT func(time.Duration)
	// Buffer 是接收缓冲上限；0 表示该方向不承载数据，无需调整。
	Buffer int
}

// sink 把解密后的帧按会话归并后交给 Receiver；每个读协程各持一份。
type sink struct {
	c       *Conn
	h       Receiver
	items   []reorder.Item
	kind    wire.Kind
	session uint32
	nonce   crypto.Nonce
}

func (s *sink) flush() {
	if len(s.items) > 0 {
		s.h.Data(s.kind, s.session, s.items)
		clear(s.items)
		s.items = s.items[:0]
	}
}

// record 解密一条记录并收集其中的帧。hdr 为记录头，body 为密文。
func (s *sink) record(seq uint64, hdr, body []byte) error {
	chunk := bufpool.Get(len(body))
	defer chunk.Release()
	plain, err := s.c.open.OpenAt(&s.nonce, seq, chunk.Bytes(), body, hdr)
	if err != nil {
		return err
	}
	for len(plain) > 0 {
		var f wire.Frame
		if f, plain, err = wire.NextFrame(plain); err != nil {
			return err
		}
		switch f.Kind {
		case wire.KindData, wire.KindExpress:
			if s.h.Data == nil {
				continue // 该方向不应携带数据
			}
			if len(s.items) > 0 && (f.Kind != s.kind || f.Session != s.session) {
				s.flush()
			}
			s.kind, s.session = f.Kind, f.Session
			chunk.Retain(1)
			s.items = append(s.items, reorder.Item{Seq: f.Seq, Data: f.Payload, Ref: chunk})
		case wire.KindPing:
			if p, ok := wire.ParsePing(f.Payload); ok {
				if s.h.RTT != nil {
					rtt := time.Duration(p.RTTMicros) * time.Microsecond
					s.c.peerRTT.Store(int64(rtt))
					s.h.RTT(rtt)
				}
				s.c.tx.feedback(p)
			}
		}
	}
	return nil
}

// ReadLoop 持续读取直到出错或连接关闭。
func (c *Conn) ReadLoop(h Receiver) error {
	defer c.rx.dec.Close()
	defer c.Close()
	s := &sink{c: c, h: h}
	defer s.flush()
	var expires time.Time
	var rcv rcvTuner
	if h.Buffer > 0 {
		rcv.init(c, h.Buffer)
	}
	for {
		if err := c.parse(s); err != nil {
			return err
		}
		s.flush()
		if now := time.Now(); expires.Sub(now) < peerTimeout-time.Second {
			expires = now.Add(peerTimeout)
			_ = c.nc.SetReadDeadline(expires)
		}
		if c.drained && c.relaxed() {
			time.Sleep(relaxTime)
		}
		before := c.w - c.r
		if err := c.fill(); err != nil {
			return err
		}
		if rcv.enabled {
			rcv.observe(c, time.Now(), c.w-c.r-before)
		}
	}
}

// parse 处理缓冲中所有完整的记录与分片。
func (c *Conn) parse(s *sink) error {
	for c.r < c.w {
		b := c.rbuf[c.r:c.w]
		if b[0] == fec.Marker {
			sh, n, ok, err := fec.Parse(b)
			if err != nil || !ok {
				return err
			}
			c.r += n
			if err := c.inOrderShard(s, &sh); err != nil {
				return err
			}
			continue
		}
		if len(b) < wire.RecordHeader {
			return nil
		}
		n, err := wire.ParseRecordHeader(b)
		if err != nil {
			return err
		}
		end := wire.RecordHeader + n
		if len(b) < end {
			return nil
		}
		seq := c.open.Seq()
		c.open.SetSeq(seq + 1)
		if err := s.record(seq, b[:wire.RecordHeader], b[wire.RecordHeader:end]); err != nil {
			return err
		}
		c.r += end
	}
	return nil
}

// ---------------------------------------------------------------- 发送

func (c *Conn) reserve(n int) []byte {
	if cap(c.wbuf) < n {
		c.wbuf = make([]byte, 0, max(n, 32<<10))
	}
	return c.wbuf[:0]
}

// sealRecord 加密 buf[start:]（已预留记录头）并返回扩展后的 buf。
func (c *Conn) sealRecord(buf []byte, start int) []byte {
	rec := buf[start:]
	wire.PutRecordHeader(rec, len(rec)-wire.RecordHeader+c.seal.Overhead())
	return buf[:start+len(c.seal.SealInPlace(rec, wire.RecordHeader))]
}

func (c *Conn) write(b []byte) error {
	n, err := c.nc.Write(b)
	c.BytesOut.Add(uint64(n))
	return err
}

func (c *Conn) writeAligned(b []byte) error {
	n, err := tcpopt.WriteAligned(c.rc, b)
	c.BytesOut.Add(uint64(n))
	return err
}

func (c *Conn) pingPayload() []byte {
	p := wire.Ping{RTTMicros: uint32(c.info.RTT / time.Microsecond)}
	p.Seen, p.Passed, p.Late = c.rx.dec.Counters()
	p.Busy = c.rx.active.Load() && cpuload.Busy() // 只在对端发送过冗余时才需要关心
	return p.Marshal()
}

// Advice 是方向级控制器给单条 lane 的指令。
type Advice struct {
	Pace uint64  // 发送速率上限（字节/秒），0 为不限
	Loss float64 // 链路随机丢段率；大于 0 且对端支持时启用冗余分片
}

// PathFunc 接收该 lane 前后两次的 TCP 状态并返回指令。
type PathFunc func(prev, cur tcpopt.Info) Advice

// waitRoom 等到拥塞窗口能容纳新数据，返回本次最多可取的字节数。
//
// 套接字“可写”只说明内核缓冲有空位，不代表数据能立刻发出。BBR 每 10 秒会进入 ProbeRTT，
// 把拥塞窗口压到 4 个包并持续 200ms 以上；若此时仍取走数据，这些包就会卡在这条 lane 上，
// 连带整个会话一起等待。先看余量，就能让其它 lane 接手。
//
// 只对 BBR 这样做：CUBIC 没有 ProbeRTT，而且只有窗口被真正用满时才会增窗，留出余量反而使它无法成长。
func (c *Conn) waitRoom(q *txq.Queue, report PathFunc) (int, error) {
	for {
		if !c.probesRTT || c.info.RTT < wanRTT && c.info.RTT > 0 {
			c.tune(time.Now(), report)
			return c.quantum, nil
		}
		info, ok := tcpopt.Query(c.rc)
		if !ok {
			return c.quantum, nil
		}
		c.apply(time.Now(), info, report)
		want := c.quantum
		if c.tx.mss > 0 {
			// 已有积压时直接凑成大块：数据反正在排队，而冗余占比能降低近一半。
			if full := fec.Capacity(c.tx.mss); want < full && q.Backlog() > 2*full {
				want = full
			}
		}
		if info.Room >= min(want, 4*info.MSS) {
			return min(want, info.Room), nil
		}
		time.Sleep(min(max(info.RTT/32, minRoomPoll), maxRoomPoll))
		if err := tcpopt.WaitWritable(c.rc); err != nil {
			return 0, err
		}
	}
}

// sendTime 估计把 n 字节连同已积压的数据全部发出所需的时间。
func (c *Conn) sendTime(n int) time.Duration {
	rate := max(c.info.PacingRate, c.info.DeliveryRate)
	if c.pace > 0 {
		rate = min(rate, c.pace)
	}
	if rate == 0 {
		return maxStall
	}
	return time.Duration(float64(n+c.unsent) / float64(rate) * 1e9)
}

// tune 周期性读取 TCP_INFO 并应用。
func (c *Conn) tune(now time.Time, report PathFunc) {
	if now.Sub(c.lastTune) < tuneInterval {
		return
	}
	if info, ok := tcpopt.Query(c.rc); ok {
		c.apply(now, info, report)
	}
}

// apply 依据 TCP 状态调整内核未发送上限和单次取数配额。
func (c *Conn) apply(now time.Time, info tcpopt.Info, report PathFunc) {
	if now.Sub(c.lastTune) < tuneInterval {
		return
	}
	c.lastTune = now
	prev := c.info
	info.Startup = c.probesRTT && tcpopt.InStartup(c.rc)
	c.info = info
	rate := float64(max(info.PacingRate, info.DeliveryRate))
	window := unsentWindow
	if !c.probesRTT {
		window = unsentWindowLoss
	}
	unsent := min(max(int(rate*window.Seconds()), minUnsent), maxUnsent)
	// 变化不大时不必再做系统调用
	if unsent > c.unsent*5/4 || unsent < c.unsent*3/4 {
		c.unsent = unsent
		tcpopt.SetUnsentLimit(c.rc, unsent)
	}
	c.quantum = min(c.unsent, maxQuantum)
	if report != nil {
		a := report(prev, info)
		if a.Pace != c.pace {
			c.pace = a.Pace
			tcpopt.SetPacing(c.rc, a.Pace)
		}
		c.tx.configure(a.Loss, info.MSS)
		if c.tx.mss > 0 { // 块太小会让冗余占比过高
			c.quantum = max(c.quantum, minShardQuantum)
		}
	}
}

// Reserved 报告该 lane 当前是否只承载快速通道的小包。
func (c *Conn) Reserved() bool {
	s := c.slot.Load()
	return s != nil && s.Reserved()
}

// WriteLoop 持续从队列取数据发送，直到出错或队列/连接关闭。
func (c *Conn) WriteLoop(q *txq.Queue, report PathFunc) error {
	defer c.Close()
	slot := q.Attach()
	c.slot.Store(slot)
	defer q.Detach(slot)
	c.addOnClose(func() { q.Detach(slot) })
	c.probesRTT = strings.HasPrefix(c.Congestion(), "bbr")
	if !c.probesRTT {
		// 基于丢包的拥塞控制在有损链路上受限于拥塞窗口，冗余只会挤占本就不够的窗口。
		c.tx.peerEarly = false
	}
	var guard stallGuard
	guard.init(c, q, slot)
	defer guard.stop()
	var pkts []txq.Packet
	for {
		// 先确认可写再取数据：这样卡住的 lane 不会占住任何数据报。
		if err := tcpopt.WaitWritable(c.rc); err != nil {
			return err
		}
		budget, err := c.waitRoom(q, report)
		if err != nil {
			return err
		}
		gather := time.Duration(0)
		if c.tx.mss > 0 {
			gather = gatherTime
		}
		var ok bool
		pkts, ok = q.Pull(slot, pkts[:0], budget, idlePing, gather)
		if !ok {
			txq.Release(pkts)
			return net.ErrClosed
		}
		now := time.Now()
		ping := len(pkts) == 0 || now.Sub(c.lastPing) >= busyPing
		seq := c.seal.Seq()
		buf := c.encode(pkts, ping)
		if ping {
			c.lastPing = now
		}
		guarded := len(pkts) > 0 && c.info.RTT >= wanRTT
		if guarded {
			guard.begin(pkts, c.sendTime(len(buf)))
		} else {
			txq.Release(pkts)
		}
		if c.tx.mss > 0 {
			err = c.writeShards(buf, seq)
		} else {
			err = c.write(buf)
		}
		if guarded {
			guard.written()
		}
		if err != nil {
			return err
		}
	}
}

// encode 把数据报打包成若干条加密记录。
func (c *Conn) encode(pkts []txq.Packet, ping bool) []byte {
	perRecord := wire.RecordHeader + c.seal.Overhead()
	need := perRecord + wire.FrameHeader + 32
	for i := range pkts {
		need += wire.FrameHeader + len(pkts[i].Data)
	}
	need += (need/recordTarget + 1) * 2 * perRecord
	buf := c.reserve(need)[:wire.RecordHeader]
	start := 0
	c.tx.ends = c.tx.ends[:0]
	if ping {
		buf = wire.AppendFrame(buf, wire.KindPing, 0, 0, c.pingPayload())
	}
	for i := range pkts {
		p := &pkts[i]
		used := len(buf) - start - wire.RecordHeader
		// 整条记录收齐后才能解密，小包单独成一条，不必等后面的大块数据
		express := i > 0 && pkts[i-1].Kind == wire.KindExpress && p.Kind != wire.KindExpress
		if used > 0 && (express || used+wire.FrameHeader+len(p.Data) > recordTarget) {
			buf = c.sealRecord(buf, start)
			start = len(buf)
			c.tx.ends = append(c.tx.ends, start)
			buf = buf[:start+wire.RecordHeader]
		}
		buf = wire.AppendFrame(buf, p.Kind, p.Session, p.Seq, p.Data)
	}
	buf = c.sealRecord(buf, start)
	c.tx.ends = append(c.tx.ends, len(buf))
	return buf
}

// PingLoop 在不承载业务数据的方向上发送保活。
func (c *Conn) PingLoop() error {
	defer c.Close()
	done := make(chan struct{})
	c.addOnClose(func() { close(done) })
	t := time.NewTicker(busyPing)
	defer t.Stop()
	for {
		select {
		case <-done:
			return net.ErrClosed
		case now := <-t.C:
			if !c.rx.active.Load() && now.Sub(c.lastPing) < idlePing-busyPing/2 {
				continue
			}
			c.lastPing = now
			c.tune(now, nil)
			if err := c.writeControl(wire.KindPing, c.pingPayload()); err != nil {
				return err
			}
		}
	}
}
