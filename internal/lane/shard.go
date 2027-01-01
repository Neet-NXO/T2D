package lane

import (
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"t2d/internal/cpuload"
	"t2d/internal/fec"
	"t2d/internal/logx"
	"t2d/internal/sniff"
	"t2d/internal/wire"
)

const (
	minShardQuantum = 16 << 10
	maxMargin       = 8
)

// lossLadder 把丢段率量化成有限档位，避免冗余度随估计值抖动。
var lossLadder = [...]float64{0.002, 0.005, 0.01, 0.015, 0.02, 0.03, 0.04, 0.05, 0.07, 0.10, 0.14, 0.20, 0.30, 0.50}

// shardTx 是分片发送端状态。除 feedback 外只由发送协程访问。
type shardTx struct {
	enc       *fec.Encoder
	ends      []int // 最近一次 encode 产生的各条记录的结束位置
	peerEarly bool  // 对端能够旁路读取
	mss       int   // 大于 0 表示当前启用分片
	loss      float64
	table     [256]uint8 // 当前档位下各 k 对应的冗余数 + 1，0 表示尚未计算

	mu       sync.Mutex
	last     wire.Ping
	margin   int // 按接收端反馈追加的冗余，用于吸收突发丢包
	calm     int
	blind    bool // 对端旁路读不到有效分片（例如路径上有代理重新分段）
	peerBusy bool // 对端 CPU 饱和
	reported bool
}

// configure 依据最新的丢包估计开关分片模式。
func (t *shardTx) configure(loss float64, mss int) {
	t.mu.Lock()
	unwanted := t.blind || t.peerBusy
	t.mu.Unlock()
	// 冗余是用 CPU 换时延；任意一端 CPU 饱和时它只会拉低吞吐，暂停直到出现余量。
	if loss <= 0 || !t.peerEarly || unwanted || mss < fec.MinSegment || cpuload.Busy() {
		t.mss = 0
		return
	}
	level := lossLadder[len(lossLadder)-1]
	for _, l := range lossLadder {
		if loss <= l {
			level = l
			break
		}
	}
	if level != t.loss {
		t.loss = level
		t.table = [256]uint8{}
	}
	t.mss = mss
}

// Sharded 报告当前是否以分片模式发送。仅限发送协程调用。
func (c *Conn) Sharded() bool { return c.tx.mss > 0 }

func (t *shardTx) parity(k int) int {
	if t.table[k] == 0 {
		t.table[k] = uint8(fec.Parity(k, t.loss) + 1)
	}
	m := int(t.table[k] - 1)
	if k > 4 { // 小块本身冗余比例已经很高
		t.mu.Lock()
		m += t.margin
		t.mu.Unlock()
	}
	return m
}

// feedback 处理接收端上报的解码情况，闭环调整冗余。
func (t *shardTx) feedback(p wire.Ping) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.peerBusy = p.Busy
	passed := p.Passed - t.last.Passed
	if passed < 32 {
		return
	}
	late := float64(p.Late-t.last.Late) / float64(passed)
	if p.Seen == t.last.Seen && p.Passed > 200 {
		t.blind = true
	}
	t.last = p
	switch {
	case late > 0.02:
		t.margin, t.calm = min(t.margin+1, maxMargin), 0
	case late < 0.004:
		if t.calm++; t.calm >= 8 && t.margin > 0 {
			t.margin, t.calm = t.margin-1, 0
		}
	default:
		t.calm = 0
	}
}

// writeShards 把 encode 的输出按块封装后发送；seq 是其中第一条记录的序号。
func (c *Conn) writeShards(buf []byte, seq uint64) error {
	capacity := fec.Capacity(c.tx.mss)
	start, first := 0, 0
	for first < len(c.tx.ends) {
		last := first
		for last+1 < len(c.tx.ends) && c.tx.ends[last+1]-start <= capacity {
			last++
		}
		end := c.tx.ends[last]
		if !fec.Fits(end-start, c.tx.mss) { // MSS 极小而记录极大：直接发送
			if err := c.writeAligned(buf[start:end]); err != nil {
				return err
			}
		} else {
			parts, err := c.tx.enc.Encode(buf[start:end], seq, last-first+1, c.tx.mss, c.tx.parity)
			if err != nil {
				return err
			}
			for _, p := range parts {
				if err := c.writeAligned(p); err != nil {
					return err
				}
			}
		}
		seq += uint64(last - first + 1)
		start, first = end, last+1
	}
	return nil
}

// shardRx 是分片接收端状态。
type shardRx struct {
	key     uint32
	dec     *fec.Decoder
	active  atomic.Bool // 对端已进入分片模式
	once    sync.Once
	earlyAt atomic.Int64 // 旁路最近一次还原出数据的时刻
}

// inOrderShard 处理按序路径上的分片。
func (c *Conn) inOrderShard(s *sink, sh *fec.Shard) error {
	c.rx.once.Do(func() {
		c.rx.active.Store(true)
		c.startEarly(s.h)
	})
	d, next, end, err := c.rx.dec.InOrder(sh)
	if err != nil {
		return err
	}
	if d != nil {
		err = c.openBlock(s, d)
		d.Release()
		if err != nil {
			return err
		}
	}
	if end {
		c.open.SetSeq(next)
	}
	return nil
}

func (c *Conn) openBlock(s *sink, d *fec.Decoded) error {
	b := d.Records
	for i := 0; i < d.Count; i++ {
		if len(b) < wire.RecordHeader {
			return wire.ErrTruncated
		}
		n, err := wire.ParseRecordHeader(b)
		if err != nil {
			return err
		}
		end := wire.RecordHeader + n
		if len(b) < end {
			return wire.ErrTruncated
		}
		if err := s.record(d.FirstSeq+uint64(i), b[:wire.RecordHeader], b[wire.RecordHeader:end]); err != nil {
			return err
		}
		b = b[end:]
	}
	return nil
}

func tcpAddrPort(a net.Addr) netip.AddrPort {
	ap := a.(*net.TCPAddr).AddrPort()
	return netip.AddrPortFrom(ap.Addr().Unmap().WithZone(""), ap.Port())
}

// early 处理旁路读到的段：它们已经到达本机，但可能仍被内核扣在乱序队列中。
// 它只是加速：任何失败都不影响按序路径。
type early struct {
	mu sync.Mutex // 连接可能在多个读取协程之间迁移，见 sniff.Handler
	s  *sink
}

// Segment 实现 sniff.Handler。
func (e *early) Segment(b []byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.s.c
	for len(b) > 0 {
		sh, n, ok, err := fec.Parse(b)
		if err != nil || !ok || !sh.Verify(c.rx.key) {
			return // 不是从分片边界开始的段（例如重传时被重新切分），交给按序路径
		}
		b = b[n:]
		d := c.rx.dec.Early(&sh)
		if d == nil {
			continue
		}
		c.rx.earlyAt.Store(time.Now().UnixNano())
		if err := c.openBlock(e.s, d); err != nil {
			c.rx.dec.Distrust(d.Block)
		}
		d.Release()
	}
}

// Flush 实现 sniff.Handler。
func (e *early) Flush() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.s.flush()
}

func (c *Conn) startEarly(h Receiver) {
	detach, err := sniff.Attach(sniff.Flow{
		Remote:   tcpAddrPort(c.nc.RemoteAddr()),
		Local:    tcpAddrPort(c.nc.LocalAddr()),
		Accepted: c.accepted,
	}, &early{s: &sink{c: c, h: h}})
	if err != nil {
		logx.Warnf("Early segment access unavailable: %v", err)
		return
	}
	c.addOnClose(detach)
}

// relaxed 报告按序路径是否可以放慢读取：旁路正常工作时，数据早已投递，
// 按序路径只剩确认和兜底的职责，没有必要为每个段唤醒一次。
func (c *Conn) relaxed() bool {
	return c.rx.active.Load() && time.Now().UnixNano()-c.rx.earlyAt.Load() < int64(200*time.Millisecond)
}
