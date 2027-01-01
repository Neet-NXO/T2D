// Package reorder 在接收端合并多条 lane 的数据，恢复会话内顺序并去重。
//
// 多 lane 并发传输必然产生 lane 间乱序。直接把乱序交给内层 TCP，会被误判为丢包而触发
// 快速重传和降窗；无限等待又会让一条 lane 的队头阻塞拖住整个会话。这里取折中：
// 缺口最多等待 hold（约为外层完成一次重传所需的时间），超时即跳过继续投递，迟到的包仍会补投。
package reorder

import (
	"math/bits"
	"sync"
	"sync/atomic"
	"time"

	"t2d/internal/bufpool"
	"t2d/internal/sysmem"
)

const (
	initialWindow = 256
	// maxWindow 是最多可跨越的序号数。万兆链路每秒约 86 万个包，窗口必须容得下整个等待时间内到达的数据，
	// 否则一次外层重传就会使窗口溢出，把已经收到的数据全部作废。环形缓冲按需增长，平时只占几 KB。
	maxWindow = 1 << 19
	// maxOut 是已恢复顺序、等待写出的字节数上限。UDP 写出跟不上时，提交数据的 lane 会在此等待，
	// 压力经 TCP 接收窗口传回发送端；若不设限，数据会在这里无限堆积，时延和内存一起失控。
	maxOut = 8 << 20
	// minSeen 是去重窗口的初始大小，随环形缓冲一起增长。
	minSeen = 1 << 15
	// staleAfter：空闲超过这个时间后，序号回退只可能是对端重建了会话。失联的 lane 会在 20 秒内被断开，
	// 更早发出的数据不可能还在路上。
	staleAfter = int64(20 * time.Second)
)

// maxHeld 限制单个会话暂存的字节数，防止异常时耗尽内存；超出后提前跳过缺口。
// 万兆 × 80ms 的链路上，等待一次重传就需要 100MB 以上。
var maxHeld = sysmem.Scaled(32, 32<<20, 512<<20)

// Item 是一个待投递的数据报；Ref 为其所在缓冲块的一个引用。
type Item struct {
	Seq  uint32
	Data []byte
	Ref  *bufpool.Chunk
}

type slot struct {
	data []byte
	ref  *bufpool.Chunk
	at   int64
}

// seen 记录最近 size 个序号是否已投递；size 为 2 的幂。
type seen struct {
	bits []uint64
	mask uint32
}

func newSeen(size int) *seen { return &seen{bits: make([]uint64, size/64), mask: uint32(size - 1)} }

func (s *seen) size() int32         { return int32(s.mask) + 1 }
func (s *seen) set(seq uint32)      { s.bits[(seq&s.mask)/64] |= 1 << (seq % 64) }
func (s *seen) clear(seq uint32)    { s.bits[(seq&s.mask)/64] &^= 1 << (seq % 64) }
func (s *seen) has(seq uint32) bool { return s.bits[(seq&s.mask)/64]&(1<<(seq%64)) != 0 }
func (s *seen) reset()              { clear(s.bits) }

// grow 扩大窗口，保留 next 之前的记录。
func (s *seen) grow(size int, next uint32) {
	if size <= int(s.size()) {
		return
	}
	n := newSeen(size)
	for i := uint32(1); i <= uint32(s.size()); i++ {
		if s.has(next - i) {
			n.set(next - i)
		}
	}
	*s = *n
}

// Stats 是累计计数。
type Stats struct {
	Duplicates atomic.Uint64 // 去重丢弃
	Late       atomic.Uint64 // 超过等待时间后才到达
	Skipped    atomic.Uint64 // 等待超时而跳过的序号
}

// Buffer 是一个会话的重排缓冲。
type Buffer struct {
	deliver func([][]byte)
	hold    *atomic.Int64 // 当前最长等待时间（纳秒），由链路 RTT 决定
	stats   *Stats

	mu      sync.Mutex
	base    time.Time
	started bool
	next    uint32 // 下一个应投递的序号
	ring    []slot
	held    int
	heldB   int
	seen    *seen
	xseen   *seen
	xmax    uint32
	xinit   bool
	alive   int64 // 最近一次收到窗口内有序数据的时刻
	xalive  int64 // 同上，快速数据

	timer  *time.Timer
	armed  bool
	closed bool

	// 同一时刻只有一个协程在写 UDP，其它协程把数据追加到 out 后立即返回，既保证会话内有序，
	// 又不会让所有 lane 都排队等在 sendmmsg 上。
	//
	// 抢到投递权的 lane 只负责写一批：若还有剩余就交给独立协程。否则在高负载下它会一直替别人投递，
	// 自己的套接字无人读取；而它那份数据的序号往往最靠前，会反过来拖住整个会话。
	out        []Item
	outB       int
	drained    sync.Cond
	spare      []Item
	pkts       [][]byte
	delivering bool
}

// New 创建重排缓冲；deliver 会被串行调用，参数仅在调用期间有效。
func New(deliver func([][]byte), hold *atomic.Int64, stats *Stats) *Buffer {
	b := &Buffer{deliver: deliver, hold: hold, stats: stats, base: time.Now(), seen: newSeen(minSeen), xseen: newSeen(minSeen)}
	b.drained.L = &b.mu
	return b
}

func (b *Buffer) now() int64 { return int64(time.Since(b.base)) }

// Push 提交一批同一会话、来自同一条 lane 的有序数据，接管各 Item 的引用。
func (b *Buffer) Push(items []Item) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		release(items)
		return
	}
	now := b.now()
	for i := range items {
		it := &items[i]
		if !b.started {
			b.started = true
			b.next = it.Seq
		}
		d := int32(it.Seq - b.next)
		if d >= maxWindow || d <= -maxWindow {
			if b.foreign(now, b.alive) {
				b.resync(it)
				b.alive = now
			} else {
				b.stats.Late.Add(1)
				b.enqueue(*it)
			}
			continue
		}
		if d < 0 && now-b.alive > staleAfter {
			b.resync(it)
			b.alive = now
			continue
		}
		b.alive = now
		if d <= -b.seen.size() {
			b.seen.grow(nextPow2(int(-d)+1), b.next)
		}
		switch {
		case d == 0:
			b.emit(it.Seq, it.Data, it.Ref)
			if b.held > 0 {
				b.drain()
			}
		case d > 0:
			b.park(it, int(d), now)
		case b.seen.has(it.Seq):
			b.stats.Duplicates.Add(1)
			it.Ref.Release()
		default:
			b.stats.Late.Add(1)
			b.seen.set(it.Seq)
			b.enqueue(*it)
		}
	}
	b.arm()
	b.flush()
}

// PushExpress 提交快速数据：去重后立即投递，接管各 Item 的引用。
func (b *Buffer) PushExpress(items []Item) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		release(items)
		return
	}
	now := b.now()
	for i := range items {
		it := &items[i]
		if !b.xinit {
			b.xinit = true
			b.xmax = it.Seq - 1
		}
		d := int32(it.Seq - b.xmax)
		if d <= -b.xseen.size() && !b.foreign(now, b.xalive) {
			b.stats.Late.Add(1)
			b.enqueue(*it)
			continue
		}
		stale := d <= 0 && now-b.xalive > staleAfter
		b.xalive = now
		switch {
		case stale || d >= b.xseen.size() || d <= -b.xseen.size():
			b.xseen.reset()
			b.xmax = it.Seq
		case d > 0:
			for s := b.xmax + 1; s != it.Seq; s++ {
				b.xseen.clear(s)
			}
			b.xmax = it.Seq
		case b.xseen.has(it.Seq):
			b.stats.Duplicates.Add(1)
			it.Ref.Release()
			continue
		}
		b.xseen.set(it.Seq)
		b.enqueue(*it)
	}
	b.flush()
}

// foreign 判断窗口之外的序号是否意味着对端重建了会话（会话过期后重建，或对端进程重启）。
//
// 不能只看序号距离：万兆下 1 秒就有近百万个包，一条停滞的 lane 恢复后送来的数据可能落后很远。
// 若因此重新同步，窗口会在新旧位置之间来回跳动，丢弃大量正常数据。
// 只有在一段时间内完全没有窗口内的数据时，才能断定旧的序号空间已经作废。
func (b *Buffer) foreign(now, alive int64) bool { return now-alive > b.hold.Load() }

func nextPow2(n int) int { return 1 << bits.Len(uint(n-1)) }

// emit 投递 next 并前移窗口。
func (b *Buffer) emit(seq uint32, data []byte, ref *bufpool.Chunk) {
	b.seen.set(seq)
	b.enqueue(Item{Seq: seq, Data: data, Ref: ref})
	b.next = seq + 1
}

func (b *Buffer) enqueue(it Item) {
	b.out = append(b.out, it)
	b.outB += len(it.Data)
}

func (b *Buffer) at(seq uint32) *slot { return &b.ring[seq&uint32(len(b.ring)-1)] }

// drain 投递从 next 开始连续可用的数据。
func (b *Buffer) drain() {
	for b.held > 0 {
		s := b.at(b.next)
		if s.ref == nil {
			return
		}
		data, ref := s.data, s.ref
		*s = slot{}
		b.held--
		b.heldB -= len(data)
		b.emit(b.next, data, ref)
	}
}

// skip 跳过 next 处的缺口，直到下一个已暂存的包。
func (b *Buffer) skip() {
	for b.held > 0 && b.at(b.next).ref == nil {
		b.seen.clear(b.next)
		b.next++
		b.stats.Skipped.Add(1)
	}
	b.drain()
}

// resync 放弃当前窗口，从 it 重新开始。
func (b *Buffer) resync(it *Item) {
	for b.held > 0 {
		b.skip()
	}
	b.seen.reset()
	b.emit(it.Seq, it.Data, it.Ref)
}

func (b *Buffer) park(it *Item, d int, now int64) {
	if d >= len(b.ring) {
		b.grow(d + 1)
	}
	s := b.at(it.Seq)
	if s.ref != nil {
		b.stats.Duplicates.Add(1)
		it.Ref.Release()
		return
	}
	*s = slot{data: it.Data, ref: it.Ref, at: now}
	b.held++
	for b.heldB += len(it.Data); b.heldB > maxHeld; {
		b.skip()
	}
}

func (b *Buffer) grow(n int) {
	size := max(initialWindow, len(b.ring))
	for size < n {
		size *= 2
	}
	old := b.ring
	b.ring = make([]slot, size)
	b.seen.grow(size, b.next) // 迟到的包可能落后整个窗口，去重范围需同步扩大
	left := b.held
	for i := uint32(0); left > 0 && int(i) < len(old); i++ {
		seq := b.next + i
		if s := old[seq&uint32(len(old)-1)]; s.ref != nil {
			*b.at(seq) = s
			left--
		}
	}
}

// firstHeld 返回缺口之后第一个暂存包的到达时刻。
func (b *Buffer) firstHeld() int64 {
	for s := b.next; ; s++ {
		if sl := b.at(s); sl.ref != nil {
			return sl.at
		}
	}
}

// arm 在存在缺口且定时器未启动时启动它。定时器只在触发时重新评估，避免每个包都操作定时器。
func (b *Buffer) arm() {
	if b.held == 0 || b.armed || b.closed {
		return
	}
	wait := b.firstHeld() + b.hold.Load() - b.now()
	b.armed = true
	d := max(time.Duration(wait), 100*time.Microsecond)
	if b.timer == nil {
		b.timer = time.AfterFunc(d, b.expire)
	} else {
		b.timer.Reset(d)
	}
}

func (b *Buffer) expire() {
	b.mu.Lock()
	b.armed = false
	if b.closed {
		b.mu.Unlock()
		return
	}
	now, hold := b.now(), b.hold.Load()
	for b.held > 0 && b.firstHeld()+hold <= now {
		b.skip()
	}
	b.arm()
	b.flush()
}

// flush 在持锁状态下进入，返回时已解锁。
func (b *Buffer) flush() {
	if b.delivering {
		for b.outB > maxOut && b.delivering && !b.closed {
			b.drained.Wait()
		}
		if b.delivering {
			b.mu.Unlock()
			return
		}
	}
	if len(b.out) == 0 {
		b.mu.Unlock()
		return
	}
	b.delivering = true
	b.deliverOne()
	if len(b.out) > 0 {
		go b.deliverRest()
	} else {
		b.delivering = false
		b.drained.Broadcast()
	}
	b.mu.Unlock()
}

// deliverRest 在独立协程中持续投递，直到没有剩余。
func (b *Buffer) deliverRest() {
	b.mu.Lock()
	for len(b.out) > 0 {
		b.deliverOne()
	}
	b.delivering = false
	b.drained.Broadcast()
	b.mu.Unlock()
}

// deliverOne 写出当前累积的全部数据；进入和返回时都持有锁，写出期间释放。
func (b *Buffer) deliverOne() {
	batch := b.out
	b.out, b.outB = b.spare[:0], 0
	b.drained.Broadcast()
	b.mu.Unlock()

	pkts := b.pkts[:0]
	for i := range batch {
		pkts = append(pkts, batch[i].Data)
	}
	b.deliver(pkts)
	clear(pkts)
	b.pkts = pkts
	release(batch)

	b.mu.Lock()
	b.spare = batch
}

func release(items []Item) {
	for i := range items {
		items[i].Ref.Release()
		items[i] = Item{}
	}
}

// Close 释放所有暂存数据。
func (b *Buffer) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	if b.timer != nil {
		b.timer.Stop()
	}
	for i := range b.ring {
		if b.ring[i].ref != nil {
			b.ring[i].ref.Release()
			b.ring[i] = slot{}
		}
	}
	b.held, b.heldB = 0, 0
	release(b.out) // 正在投递的那一批已经从 out 中取走，由投递者归还
	b.out, b.outB = nil, 0
	b.drained.Broadcast()
}
