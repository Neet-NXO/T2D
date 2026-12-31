// Package reorder 在接收端合并多条 lane 的数据，恢复会话内顺序并去重。
//
// 多 lane 并发传输必然产生 lane 间乱序。直接把乱序交给内层 TCP，会被误判为丢包而触发
// 快速重传和降窗；无限等待又会让一条 lane 的队头阻塞拖住整个会话。这里取折中：
// 缺口最多等待 hold（约为外层完成一次重传所需的时间），超时即跳过继续投递，迟到的包仍会补投。
package reorder

import (
	"sync"
	"sync/atomic"
	"time"

	"t2d/internal/bufpool"
)

const (
	initialWindow = 256
	maxWindow     = 1 << 15 // 最多暂存的包数
	seenBits      = 1 << 15 // 去重窗口
)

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

// seen 记录最近 seenBits 个序号是否已投递。
type seen struct {
	bits [seenBits / 64]uint64
}

func (s *seen) set(seq uint32)      { s.bits[(seq%seenBits)/64] |= 1 << (seq % 64) }
func (s *seen) clear(seq uint32)    { s.bits[(seq%seenBits)/64] &^= 1 << (seq % 64) }
func (s *seen) has(seq uint32) bool { return s.bits[(seq%seenBits)/64]&(1<<(seq%64)) != 0 }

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
	seen    *seen
	xseen   *seen
	xmax    uint32
	xinit   bool

	timer  *time.Timer
	armed  bool
	closed bool

	// 投递采用“合并者”模式：同一时刻只有一个 lane 协程在写 UDP，其它协程把数据追加到 out 后立即返回，
	// 既保证会话内有序，又不会让所有 lane 都排队等在 sendmmsg 上。
	out        []Item
	spare      []Item
	pkts       [][]byte
	delivering bool
}

// New 创建重排缓冲；deliver 会被串行调用，参数仅在调用期间有效。
func New(deliver func([][]byte), hold *atomic.Int64, stats *Stats) *Buffer {
	return &Buffer{deliver: deliver, hold: hold, stats: stats, base: time.Now(), seen: new(seen), xseen: new(seen)}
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
	now := int64(-1)
	for i := range items {
		it := &items[i]
		if !b.started {
			b.started = true
			b.next = it.Seq
		}
		d := int32(it.Seq - b.next)
		switch {
		case d == 0:
			b.emit(it.Seq, it.Data, it.Ref)
			if b.held > 0 {
				b.drain()
			}
		case d > 0:
			if now < 0 {
				now = b.now()
			}
			b.park(it, int(d), now)
		case d <= -seenBits:
			b.resync(it) // 远远落后于窗口：对端重建了会话
		case b.seen.has(it.Seq):
			b.stats.Duplicates.Add(1)
			it.Ref.Release()
		default:
			b.stats.Late.Add(1)
			b.seen.set(it.Seq)
			b.out = append(b.out, *it)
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
	for i := range items {
		it := &items[i]
		if !b.xinit {
			b.xinit = true
			b.xmax = it.Seq - 1
		}
		switch d := int32(it.Seq - b.xmax); {
		case d >= seenBits || d <= -seenBits: // 跳变超过窗口：对端重建了会话
			*b.xseen = seen{}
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
		b.out = append(b.out, *it)
	}
	b.flush()
}

// emit 投递 next 并前移窗口。
func (b *Buffer) emit(seq uint32, data []byte, ref *bufpool.Chunk) {
	b.seen.set(seq)
	b.out = append(b.out, Item{Seq: seq, Data: data, Ref: ref})
	b.next = seq + 1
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
	*b.seen = seen{}
	b.emit(it.Seq, it.Data, it.Ref)
}

func (b *Buffer) park(it *Item, d int, now int64) {
	if d >= maxWindow {
		b.resync(it)
		return
	}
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
}

func (b *Buffer) grow(n int) {
	size := max(initialWindow, len(b.ring))
	for size < n {
		size *= 2
	}
	old := b.ring
	b.ring = make([]slot, size)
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
	if b.delivering || len(b.out) == 0 {
		b.mu.Unlock()
		return
	}
	b.delivering = true
	for len(b.out) > 0 {
		batch := b.out
		b.out = b.spare[:0]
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
	b.delivering = false
	b.mu.Unlock()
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
	b.held = 0
	if !b.delivering {
		release(b.out)
	}
	b.out = nil
}
