// Package txq 是一个方向上所有 lane 共享的发送队列。
//
// 设计要点：
//
//  1. 拉取式调度。数据报先进入共享队列，lane 只有在自己的 TCP 套接字真正可写时才来取。
//     某条 lane 因丢包而卡住时，它自然取得少，其余 lane 自动多分担，不会有数据被“预先绑定”到坏 lane 上。
//  2. 序号在出队时分配。被 AQM 丢弃的包不会在接收端留下空洞，也就不会触发重排等待。
//  3. 每个会话独立排队并按 DRR 轮转，一个会话的大流量不会饿死其它会话。
//  4. 队列有界：CoDel 控制时延，另有陈旧丢弃与字节上限兜底。
//  5. 快速通道与机会性冗余：对乱序不敏感的小包（内层 ACK、语音、按键）优先出队；链路有丢包时，
//     在令牌预算内把小流量额外复制到另一条 lane，避免单条 TCP 的队头阻塞变成业务卡顿。
package txq

import (
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"t2d/internal/bufpool"
	"t2d/internal/wire"
)

const (
	expressMax    = 256       // 快速通道的最大包长：覆盖内层纯 ACK（含 SACK）、语音、游戏操作
	drrQuantum    = 16 << 10  // DRR 每轮配额
	dupBurst      = 48 << 10  // 冗余令牌桶容量
	dupMinRate    = 96 << 10  // 冗余的保底速率（字节/秒）
	dupShare      = 16        // 冗余最多占实际吞吐的 1/16
	gatherMinRate = 256 << 10 // 低于该速率（字节/秒）不聚批：稀疏流更在意时延
	dupFresh      = int64(8 * time.Millisecond)
	reinjectFresh = int64(200 * time.Millisecond)
	expressStale  = int64(500 * time.Millisecond)
	reserveLanes  = 5                  // 至少有这么多条 lane 时才会留出一条专供小包
	reserveFor    = int64(time.Second) // 小包与积压数据并存的状态持续多久
	minBacklogCap = 512 << 10
	// capTime / maxBacklogCap：字节上限按实际速率放宽到这么长时间的数据量。固定的几 MB 在万兆下只有 3ms，
	// 一次正常的突发就会溢出；真正约束时延的是 CoDel 与陈旧丢弃，字节上限只负责兜底内存。
	capTime       = 0.02
	maxBacklogCap = 64 << 20
	// commitBytes 是批次自动提交的阈值。UDP GRO 一次系统调用可读出数 MB，
	// 若处理完整批才提交，lane 会先空等再被瞬间塞满。
	commitBytes = 128 << 10
)

// Packet 是一次出队的结果。
type Packet struct {
	Kind    wire.Kind
	Session uint32
	Seq     uint32
	Data    []byte
	chunk   *bufpool.Chunk
}

type entry struct {
	c    *bufpool.Chunk
	data []byte
	ts   int64
}

// fifo 是可增长的环形队列。
type fifo struct {
	buf   []entry
	head  int
	count int
	bytes int
}

func (f *fifo) push(e entry) {
	if f.count == len(f.buf) {
		grown := make([]entry, max(64, 2*len(f.buf)))
		for i := 0; i < f.count; i++ {
			grown[i] = f.buf[(f.head+i)&(len(f.buf)-1)]
		}
		f.buf, f.head = grown, 0
	}
	f.buf[(f.head+f.count)&(len(f.buf)-1)] = e
	f.count++
	f.bytes += len(e.data)
}

func (f *fifo) front() *entry { return &f.buf[f.head] }

func (f *fifo) pop() entry {
	e := f.buf[f.head]
	f.buf[f.head] = entry{}
	f.head = (f.head + 1) & (len(f.buf) - 1)
	f.count--
	f.bytes -= len(e.data)
	return e
}

// Flow 是一个会话在本队列中的状态。
type Flow struct {
	session uint32
	seq     uint32
	xseq    uint32
	bulk    fifo
	express fifo
	aqm     codel
	deficit int
	active  bool
	closed  bool
}

// NewFlow 为会话创建流状态。
//
// 起始序号随机：会话可能只在一端过期后重建（或一端重启），此时新序号会落在对端旧窗口之外，
// 接收端据此识别并重新同步；若总是从 1 开始，新数据会被误判为旧数据的重复而丢弃。
func NewFlow(session uint32) *Flow {
	return &Flow{session: session, seq: rand.Uint32(), xseq: rand.Uint32()}
}

type dup struct {
	p       Packet
	from    *Slot
	expires int64
}

// Slot 代表一条正在从队列取数据的 lane 连接。
type Slot struct {
	wake     chan struct{}
	idle     bool
	closed   bool
	reserved atomic.Bool
}

// Reserved 报告这条 lane 当前是否只发送快速通道的小包。
func (s *Slot) Reserved() bool { return s.reserved.Load() }

// Stats 是队列累计计数。
type Stats struct {
	Dropped    atomic.Uint64 // AQM / 溢出丢弃的包数
	Duplicated atomic.Uint64 // 额外冗余发送的包数
	Reinjected atomic.Uint64 // 因 lane 停滞而改由其它 lane 重发的包数
}

// Queue 是共享发送队列。
type Queue struct {
	mu       sync.Mutex
	active   []*Flow // 有数据的会话，按 DRR 轮转
	slots    []*Slot // 全部在线的 lane
	special  *Slot   // 专供小包的 lane，见 reserveLocked
	xAt      int64   // 最近一次有小包到来
	fullAt   int64   // 最近一次有序数据出现积压
	idle     []*Slot
	gather   *Slot // 正在聚批的 lane；期间不唤醒其它 lane
	gatherN  int   // 聚批目标字节数
	dups     []dup
	bytes    int
	capacity int
	closed   bool
	target   int64
	interval int64
	stale    int64
	lossy    bool
	tokens   int64
	tokensAt int64
	rate     float64 // 出队速率估计（字节/秒）
	rateB    int
	rateAt   int64
	base     time.Time
	Stats    Stats
}

// New 创建队列，capacity 是字节上限。
func New(capacity int) *Queue {
	q := &Queue{capacity: max(capacity, minBacklogCap), base: time.Now(), tokens: dupBurst}
	q.SetPath(100*time.Millisecond, false)
	return q
}

func (q *Queue) now() int64 { return int64(time.Since(q.base)) }

// SetPath 由 lane 监控周期性更新：rtt 是外层链路往返时延，lossy 表示近期观测到重传。
func (q *Queue) SetPath(rtt time.Duration, lossy bool) {
	interval := min(max(2*rtt, 100*time.Millisecond), 500*time.Millisecond)
	q.mu.Lock()
	q.interval = int64(interval)
	// 内层 CUBIC 遇到丢包会退避三成，队列太短就填不满链路。小包走快速通道，不受这段排队影响。
	q.target = int64(interval / 5)
	// 陈旧丢弃：对不响应拥塞信号的流量（内层 UDP 灌包）给出时延硬上限。
	q.stale = int64(min(max(2*rtt, 200*time.Millisecond), 600*time.Millisecond))
	q.lossy = lossy
	q.mu.Unlock()
}

// Batch 在读协程内累积一批数据报，一次加锁提交。不可并发使用。
type Batch struct {
	q     *Queue
	items []batchItem
	bytes int
}

type batchItem struct {
	f *Flow
	e entry
	x bool
}

// NewBatch 创建提交批次。
func (q *Queue) NewBatch() *Batch { return &Batch{q: q} }

// Add 把一个数据报加入批次；累积到一定字节数会自动提交。
// owner 非 nil 时直接引用它所拥有的内存，否则复制一份。
func (b *Batch) Add(f *Flow, data []byte, owner *bufpool.Chunk) {
	if owner != nil {
		owner.Retain(1)
	} else {
		owner = bufpool.Get(len(data))
		data = owner.Bytes()[:copy(owner.Bytes(), data)]
	}
	b.items = append(b.items, batchItem{f: f, e: entry{c: owner, data: data}, x: Reorderable(data)})
	if b.bytes += len(data); b.bytes >= commitBytes {
		b.Commit()
	}
}

// Commit 提交批次并在需要时唤醒空闲 lane。
func (b *Batch) Commit() {
	if len(b.items) == 0 {
		return
	}
	q := b.q
	q.mu.Lock()
	now := q.now()
	for i := range b.items {
		it := &b.items[i]
		if q.closed || it.f.closed {
			it.e.c.Release()
			continue
		}
		it.e.ts = now
		if it.x {
			q.xAt = now
			it.f.express.push(it.e)
		} else {
			it.f.bulk.push(it.e)
		}
		q.bytes += len(it.e.data)
		if !it.f.active {
			it.f.active = true
			it.f.deficit = drrQuantum
			q.active = append(q.active, it.f)
		}
	}
	limit := max(q.capacity, min(int(q.rate*capTime), maxBacklogCap))
	for q.bytes > limit && q.shedLocked() {
	}
	q.reserveLocked(now)
	q.wakeLocked(nil)
	q.mu.Unlock()
	clear(b.items)
	b.items, b.bytes = b.items[:0], 0
}

// Reorderable 判断数据报是否可以走快速通道（允许与同会话其它包乱序）。
//
// 只对能确认的 WireGuard 小报文启用：WireGuard 自带 8192 包的抗重放窗口，天然容忍乱序和重复。
// 其它协议（例如默认重放窗口只有 32/64 包的 IPsec、OpenVPN）一律保持会话内严格有序。
func Reorderable(p []byte) bool {
	return len(p) <= expressMax && len(p) >= 32 &&
		p[0] >= 1 && p[0] <= 4 && p[1] == 0 && p[2] == 0 && p[3] == 0
}

// shedLocked 从积压最多的会话队头丢一个包（队头丢包能让内层最快感知拥塞）。
func (q *Queue) shedLocked() bool {
	var fat *Flow
	for _, f := range q.active {
		if fat == nil || f.bulk.bytes+f.express.bytes > fat.bulk.bytes+fat.express.bytes {
			fat = f
		}
	}
	if fat == nil {
		return false
	}
	if fat.bulk.count > 0 {
		q.discardLocked(&fat.bulk)
	} else if fat.express.count > 0 {
		q.discardLocked(&fat.express)
	} else {
		return false
	}
	return true
}

func (q *Queue) discardLocked(f *fifo) {
	e := f.pop()
	q.bytes -= len(e.data)
	e.c.Release()
	q.Stats.Dropped.Add(1)
}

// wakeLocked 唤醒一条空闲 lane（排除 except）。先空闲者先唤醒，使各 lane 的拥塞窗口都保持活跃。
func (q *Queue) wakeLocked(except *Slot) {
	if q.bytes == 0 && len(q.dups) == 0 {
		return
	}
	if s := q.special; s != nil && s.idle && s != except && q.expressLocked() {
		q.wakeSlotLocked(s)
		if !q.anyBulkLocked() {
			return
		}
	}
	if g := q.gather; g != nil {
		if q.bytes < q.gatherN {
			return
		}
		q.gather = nil
		g.wake <- struct{}{}
		if q.bytes < 2*q.gatherN {
			return // 这些数据将由它取走
		}
	}
	for _, s := range q.idle {
		if s != except && s != q.special {
			q.wakeSlotLocked(s)
			return
		}
	}
}

func (q *Queue) wakeSlotLocked(s *Slot) {
	q.dropIdleLocked(s)
	s.wake <- struct{}{} // 容量为 1，且只有 idle 状态才会发送，不会阻塞
}

func (q *Queue) dropIdleLocked(s *Slot) {
	s.idle = false
	if i := slices.Index(q.idle, s); i >= 0 {
		q.idle = slices.Delete(q.idle, i, i+1)
	}
}

// reserveLocked 决定是否留出一条 lane 专供小包。
//
// 链路跑满时，小包即使越过了用户态队列，仍要等某条 lane 腾出空位，再排在内核里尚未发出的数据之后，
// 多出几毫秒。专用 lane 的内核队列始终是空的，写入即发出。只在小包与积压的大块数据并存时启用：
// 其余时候留出一条 lane 是浪费，而且稀疏流轮流使用各条 lane 可以避免一次丢包阻塞后续所有小包。
func (q *Queue) reserveLocked(now int64) {
	mixed := q.xAt > 0 && now-q.xAt < reserveFor && q.fullAt > 0 && now-q.fullAt < reserveFor
	if mixed && len(q.slots) >= reserveLanes {
		if q.special == nil {
			q.special = q.slots[len(q.slots)-1]
			q.special.reserved.Store(true)
		}
	} else if q.special != nil {
		q.special.reserved.Store(false)
		q.special = nil
	}
}

func (q *Queue) expressLocked() bool {
	for _, f := range q.active {
		if f.express.count > 0 {
			return true
		}
	}
	return false
}

// workLocked 报告是否有 s 可以发送的数据。
func (q *Queue) workLocked(s *Slot) bool {
	if s == q.special {
		return q.expressLocked()
	}
	return q.bytes > 0
}

// Attach 注册一条 lane 连接。
func (q *Queue) Attach() *Slot {
	s := &Slot{wake: make(chan struct{}, 1)}
	q.mu.Lock()
	q.slots = append(q.slots, s)
	q.mu.Unlock()
	return s
}

// Detach 注销 lane 连接并让阻塞中的 Pull 返回。
func (q *Queue) Detach(s *Slot) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	q.dropIdleLocked(s)
	if i := slices.Index(q.slots, s); i >= 0 {
		q.slots = slices.Delete(q.slots, i, i+1)
	}
	if q.special == s {
		q.special = nil // 下次提交时会另选一条
	}
	if q.gather == s {
		q.gather = nil
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	// 该 lane 可能刚被选中唤醒却没来得及取数据，把机会让给别的 lane。
	q.wakeLocked(s)
}

// Pull 取出最多 maxBytes 的数据报追加到 out。
// 没有数据时阻塞；超过 idleFor 仍无数据则返回空结果（调用方用来发送保活）。
// gather > 0 时，若数据不足 maxBytes 会最多等待这么久以凑成更大的批次（分片冗余在大批次下更划算）。
// ok=false 表示 lane 或队列已关闭。返回的 Packet 用完后必须交给 Release。
func (q *Queue) Pull(s *Slot, out []Packet, maxBytes int, idleFor, gather time.Duration) (_ []Packet, ok bool) {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	q.mu.Lock()
	for {
		if q.closed || s.closed {
			q.mu.Unlock()
			return out, false
		}
		if gather > 0 && q.rate > gatherMinRate && q.bytes > 0 && q.bytes < maxBytes && q.gather == nil && s != q.special {
			q.gatherLocked(s, maxBytes, gather)
			if q.closed || s.closed {
				q.mu.Unlock()
				return out, false
			}
		}
		out = q.takeLocked(s, out, maxBytes)
		if len(out) > 0 {
			q.wakeLocked(s)
			q.mu.Unlock()
			return out, true
		}
		s.idle = true
		q.idle = append(q.idle, s)
		q.mu.Unlock()

		if timer == nil {
			timer = time.NewTimer(idleFor)
		}
		select {
		case <-s.wake:
			q.mu.Lock()
		case <-timer.C:
			q.mu.Lock()
			if s.idle {
				q.dropIdleLocked(s)
			} else { // 与唤醒竞争：消费掉信号，避免遗留到下一次
				select {
				case <-s.wake:
				default:
				}
			}
			if q.workLocked(s) && !q.closed && !s.closed {
				timer = nil // 已触发，下一轮重新计时
				continue
			}
			alive := !q.closed && !s.closed
			q.mu.Unlock()
			return out, alive
		}
	}
}

// gatherLocked 等待更多数据到来；进入和返回时都持有锁。
func (q *Queue) gatherLocked(s *Slot, target int, d time.Duration) {
	q.gather, q.gatherN = s, target
	q.mu.Unlock()
	t := time.NewTimer(d)
	select {
	case <-s.wake:
		t.Stop()
		q.mu.Lock()
	case <-t.C:
		q.mu.Lock()
		if q.gather == s {
			q.gather = nil
		} else {
			select {
			case <-s.wake:
			default:
			}
		}
	}
}

func (q *Queue) takeLocked(s *Slot, out []Packet, maxBytes int) []Packet {
	now := q.now()
	budget := maxBytes

	// 先取其它 lane 留下的冗余副本；过期的副本没有意义。
	if len(q.dups) > 0 {
		kept := q.dups[:0]
		for _, d := range q.dups {
			switch {
			case now > d.expires:
				d.p.chunk.Release()
			case d.from == s || budget <= 0:
				kept = append(kept, d)
			default:
				out = append(out, d.p)
				budget -= len(d.p.Data)
				q.Stats.Duplicated.Add(1)
			}
		}
		clear(q.dups[len(kept):])
		q.dups = kept
	}

	first := len(out)
	taken := 0
	// 快速通道：所有会话的小包优先，但不超过一半配额。
	xbudget := max(budget/2, expressMax)
	for i := 0; i < len(q.active) && xbudget > 0; i++ {
		f := q.active[i]
		for f.express.count > 0 && xbudget > 0 {
			if now-f.express.front().ts > expressStale {
				q.discardLocked(&f.express)
				continue
			}
			e := f.express.pop()
			f.xseq++
			out = append(out, Packet{Kind: wire.KindExpress, Session: f.session, Seq: f.xseq, Data: e.data, chunk: e.c})
			q.bytes -= len(e.data)
			xbudget -= len(e.data)
			budget -= len(e.data)
			taken += len(e.data)
		}
	}
	if s == q.special {
		if q.reserveLocked(now); s == q.special {
			q.accountLocked(now, taken)
			if q.lossy && len(out) > first {
				q.duplicateLocked(s, out[first:], now)
			}
			return out
		}
	}
	// 有序数据：会话间 DRR。
	for len(q.active) > 0 && budget > 0 {
		f := q.active[0]
		for f.bulk.count > 0 && budget > 0 && f.deficit > 0 {
			sojourn := now - f.bulk.front().ts
			if sojourn > q.stale || f.aqm.drop(now, sojourn, q.target, q.interval, f.bulk.bytes) {
				q.discardLocked(&f.bulk)
				continue
			}
			e := f.bulk.pop()
			f.seq++
			out = append(out, Packet{Kind: wire.KindData, Session: f.session, Seq: f.seq, Data: e.data, chunk: e.c})
			q.bytes -= len(e.data)
			budget -= len(e.data)
			taken += len(e.data)
			f.deficit -= len(e.data)
		}
		if f.bulk.count == 0 {
			if f.express.count > 0 && len(q.active) == 1 {
				break // 剩余的快速包留给下一次
			}
			q.active = q.active[1:]
			if f.express.count > 0 {
				q.active = append(q.active, f)
				if !q.anyBulkLocked() {
					break
				}
			} else {
				f.active = false
			}
			continue
		}
		if f.deficit <= 0 {
			f.deficit += drrQuantum
			q.active = append(q.active[1:], f)
		}
	}
	if q.anyBulkLocked() {
		q.fullAt = now
	}
	q.accountLocked(now, taken)
	if q.lossy && len(out) > first {
		q.duplicateLocked(s, out[first:], now)
	}
	return out
}

func (q *Queue) anyBulkLocked() bool {
	for _, f := range q.active {
		if f.bulk.count > 0 {
			return true
		}
	}
	return false
}

// accountLocked 维护出队速率与冗余令牌。
func (q *Queue) accountLocked(now int64, taken int) {
	q.rateB += taken
	if dt := now - q.rateAt; dt >= int64(100*time.Millisecond) {
		cur := float64(q.rateB) / (float64(dt) / 1e9)
		q.rate = 0.7*q.rate + 0.3*cur
		q.rateB, q.rateAt = 0, now
	}
	if dt := now - q.tokensAt; dt > int64(time.Millisecond) {
		refill := (dupMinRate + q.rate/dupShare) * float64(dt) / 1e9
		q.tokens = min(dupBurst, q.tokens+int64(refill))
		q.tokensAt = now
	}
}

// duplicateLocked 在令牌预算内为刚取出的包登记冗余副本，由另一条 lane 发送。
//
// 快速包总是候选；有序包只在队列已空时（稀疏流，或一阵突发的尾部）才复制——
// 它们后面没有后续数据触发快速重传，一旦丢失就要等 RTO，代价最大。
func (q *Queue) duplicateLocked(s *Slot, pkts []Packet, now int64) {
	tail := q.bytes == 0
	added := false
	for i := len(pkts) - 1; i >= 0; i-- {
		p := &pkts[i]
		cost := int64(len(p.Data) + wire.FrameHeader)
		if p.Kind == wire.KindExpress {
			if q.tokens < cost {
				continue
			}
		} else if !tail || q.tokens-cost < dupBurst/2 {
			continue
		}
		q.tokens -= cost
		p.chunk.Retain(1)
		q.dups = append(q.dups, dup{p: *p, from: s, expires: now + dupFresh})
		added = true
	}
	if added {
		q.wakeLocked(s)
	}
}

// Reinject 把 s 已取走但迟迟未能发出的数据报交给其它 lane 再发一次；调用方仍持有原引用。
func (q *Queue) Reinject(s *Slot, pkts []Packet) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	expires := q.now() + reinjectFresh
	for i := range pkts {
		pkts[i].chunk.Retain(1)
		q.dups = append(q.dups, dup{p: pkts[i], from: s, expires: expires})
	}
	q.Stats.Reinjected.Add(uint64(len(pkts)))
	q.wakeLocked(s)
}

// Release 归还 Pull 返回的数据报。
func Release(pkts []Packet) {
	for i := range pkts {
		pkts[i].chunk.Release()
		pkts[i] = Packet{}
	}
}

// CloseFlow 丢弃会话的积压数据；之后的提交会被忽略。
func (q *Queue) CloseFlow(f *Flow) {
	q.mu.Lock()
	defer q.mu.Unlock()
	f.closed = true
	for f.bulk.count > 0 {
		e := f.bulk.pop()
		q.bytes -= len(e.data)
		e.c.Release()
	}
	for f.express.count > 0 {
		e := f.express.pop()
		q.bytes -= len(e.data)
		e.c.Release()
	}
}

// Close 关闭队列，所有 Pull 立即返回。
func (q *Queue) Close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.closed = true
	for _, s := range q.idle {
		s.idle = false
		s.wake <- struct{}{}
	}
	if q.gather != nil {
		q.gather.wake <- struct{}{}
		q.gather = nil
	}
	q.idle = nil
	for _, f := range q.active {
		for f.bulk.count > 0 {
			e := f.bulk.pop()
			e.c.Release()
		}
		for f.express.count > 0 {
			e := f.express.pop()
			e.c.Release()
		}
	}
	for _, d := range q.dups {
		d.p.chunk.Release()
	}
	q.active, q.dups, q.bytes = nil, nil, 0
}

// Backlog 返回当前排队字节数。
func (q *Queue) Backlog() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.bytes
}
