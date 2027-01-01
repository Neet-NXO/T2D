// Package tunnel 把 lane、发送队列和重排缓冲组合成一个方向上的收发端。
// 客户端的上行发送端与服务端的下行发送端是同一套实现，反之亦然。
package tunnel

import (
	"sync"
	"sync/atomic"
	"time"

	"t2d/internal/config"
	"t2d/internal/lane"
	"t2d/internal/reorder"
	"t2d/internal/tcpopt"
	"t2d/internal/txq"
	"t2d/internal/wire"
)

const (
	pathInterval = 50 * time.Millisecond
	lossMemory   = 30 * time.Second // 最近这段时间内出现过重传即视为有损链路

	minHold     = 80 * time.Millisecond
	maxHold     = 800 * time.Millisecond
	defaultHold = 300 * time.Millisecond
	holdSlack   = 50 * time.Millisecond // 内核定时器与调度的余量；低 RTT 链路上它比 RTT 本身更重要
)

// Sender 是一个方向的发送端。
type Sender struct {
	Queue *txq.Queue

	mu       sync.Mutex
	gov      governor
	rtt      time.Duration
	lossAt   time.Time
	shardAt  time.Time // 最近一次有 lane 以分片模式发送
	updated  time.Time
	retrans  atomic.Uint64
	segments atomic.Uint64
}

// NewSender 创建发送端。
func NewSender(capacity int) *Sender { return &Sender{Queue: txq.New(capacity)} }

// Run 在一条 lane 上发送数据，阻塞直到连接结束。
func (s *Sender) Run(c *lane.Conn) error {
	errc := make(chan error, 1)
	go func() { errc <- c.ReadLoop(lane.Receiver{}) }()
	share := &laneShare{}
	s.mu.Lock()
	s.gov.join(share)
	s.mu.Unlock()
	werr := c.WriteLoop(s.Queue, func(prev, cur tcpopt.Info) lane.Advice { return s.report(share, prev, cur, c.Sharded(), c.Reserved()) })
	s.mu.Lock()
	s.gov.leave(share)
	s.mu.Unlock()
	rerr := <-errc
	return firstCause(werr, rerr)
}

// report 汇总一条 lane 的 TCP 状态，返回对它的指令。
func (s *Sender) report(l *laneShare, prev, cur tcpopt.Info, sharded, reserved bool) lane.Advice {
	retrans := cur.Retrans - prev.Retrans
	s.retrans.Add(retrans)
	s.segments.Add(cur.Segments - prev.Segments)
	now, backlogged := time.Now(), s.Queue.Backlog() > 0
	s.mu.Lock()
	if retrans > 0 {
		s.lossAt = now
	}
	l.reserved = reserved
	if cur.RTT > 0 && !reserved {
		if s.rtt == 0 {
			s.rtt = cur.RTT
		} else {
			s.rtt += (cur.RTT - s.rtt) / 8
		}
	}
	advice := lane.Advice{Pace: s.gov.update(now, l, prev, cur, backlogged), Loss: s.gov.randomLoss()}
	if sharded {
		s.shardAt = now
	}
	due := now.Sub(s.updated) >= pathInterval
	if due {
		s.updated = now
	}
	// 分片自带冗余；只有无法使用分片时才需要跨 lane 复制。
	rtt, lossy := s.rtt, !s.lossAt.IsZero() && now.Sub(s.lossAt) < lossMemory && now.Sub(s.shardAt) > time.Second
	s.mu.Unlock()
	if due {
		s.Queue.SetPath(rtt, lossy)
	}
	return advice
}

// Snapshot 返回平滑 RTT、累计重传段数与累计发送段数。
func (s *Sender) Snapshot() (rtt time.Duration, retrans, segments uint64) {
	s.mu.Lock()
	rtt = s.rtt
	s.mu.Unlock()
	return rtt, s.retrans.Load(), s.segments.Load()
}

// Receiver 是一个方向的接收端公共状态。
type Receiver struct {
	Hold  atomic.Int64 // 重排缓冲的最长等待时间（纳秒）
	Stats reorder.Stats
	rtt   atomic.Int64
}

// NewReceiver 创建接收端。
func NewReceiver() *Receiver {
	r := &Receiver{}
	r.Hold.Store(int64(defaultHold))
	return r
}

// ObserveRTT 依据发送端上报的 RTT 更新等待时间。
//
// 外层丢一个段后，重传约在 1.25 RTT 后到达；若重传包又丢了，则约需 2.5 RTT。
// 等待时间必须覆盖后一种情况：丢包率 1% 时每秒都会发生多次，一旦提前跳过，内层 TCP 就会看到
// “丢包”，CUBIC 随即停止增窗（实测 1.5 RTT 与 3 RTT 相比，内层 CUBIC 吞吐相差约 3 倍）。
// 没有缺口时不会产生任何等待，因此放宽上限只影响极少数尾部事件。
func (r *Receiver) ObserveRTT(rtt time.Duration) {
	if rtt <= 0 {
		return
	}
	cur := time.Duration(r.rtt.Load())
	if rtt > cur {
		cur = rtt
	} else {
		cur -= (cur - rtt) / 8
	}
	r.rtt.Store(int64(cur))
	r.Hold.Store(int64(HoldFor(cur)))
}

// HoldFor 返回给定 RTT 对应的等待时间。
func HoldFor(rtt time.Duration) time.Duration {
	return min(max(rtt*3+holdSlack, minHold), maxHold)
}

// Run 在一条 lane 上接收数据，阻塞直到连接结束。
func (r *Receiver) Run(c *lane.Conn, data func(kind wire.Kind, session uint32, items []reorder.Item)) error {
	errc := make(chan error, 1)
	go func() { errc <- c.PingLoop() }()
	rerr := c.ReadLoop(lane.Receiver{Data: data, RTT: r.ObserveRTT, Buffer: config.TCPBuffer()})
	werr := <-errc
	return firstCause(rerr, werr)
}
