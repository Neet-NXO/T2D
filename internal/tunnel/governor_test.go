package tunnel

import (
	"math/rand/v2"
	"testing"
	"time"

	"t2d/internal/tcpopt"
)

// link 模拟一个瓶颈：固定带宽、固定传播时延、可选随机丢包与外部竞争流量造成的排队。
type link struct {
	capacity float64 // 字节/秒
	base     time.Duration
	loss     float64
	foreign  time.Duration
	jitter   time.Duration
	queue    float64
}

// run 以“想发多少发多少”的 lane 驱动 governor，返回后半程的平均排队时延与利用率。
func (l *link) run(g *governor, lanes int, d time.Duration) (queued time.Duration, util float64) {
	const mss, tick = 1448, 50 * time.Millisecond
	shares := make([]*laneShare, lanes)
	prev := make([]tcpopt.Info, lanes)
	pace := make([]uint64, lanes)
	for i := range shares {
		shares[i] = &laneShare{}
		g.join(shares[i])
	}
	now := time.Unix(1000, 0)
	var qsum, delivered float64
	n := 0
	for e := time.Duration(0); e < d; e += tick {
		now = now.Add(tick)
		want := 0.0
		for i := range pace {
			r := l.capacity * 1.3 / float64(lanes) // 不受约束时合计超发 30%
			if pace[i] > 0 {
				r = min(r, float64(pace[i]))
			}
			want += r
		}
		in := want * tick.Seconds()
		out := min(l.queue+in, l.capacity*tick.Seconds())
		l.queue = min(l.queue+in-out, l.capacity*0.1)
		rtt := l.base + l.foreign + time.Duration(l.queue/l.capacity*1e9)
		for i := range shares {
			rtt := rtt
			if l.jitter > 0 {
				rtt += rand.N(l.jitter)
			}
			cur := prev[i]
			segs := out / float64(lanes) / mss
			cur.MSS, cur.RTT, cur.MinRTT = mss, rtt, l.base
			cur.Delivered += uint64(segs)
			cur.Segments += uint64(segs)
			for s := 0; s < int(segs); s++ {
				if rand.Float64() < l.loss {
					cur.Retrans++
				}
			}
			pace[i] = g.update(now, shares[i], prev[i], cur)
			prev[i] = cur
		}
		if e > d/2 {
			qsum += l.queue / l.capacity
			delivered += out / (l.capacity * tick.Seconds())
			n++
		}
	}
	return time.Duration(qsum / float64(n) * 1e9), delivered / float64(n)
}

func TestGovernorDrainsSelfInflictedQueue(t *testing.T) {
	var g governor
	l := &link{capacity: 12.5e6, base: 80 * time.Millisecond}
	q, util := l.run(&g, 4, 60*time.Second)
	t.Logf("queue=%v util=%.2f", q, util)
	if q > 40*time.Millisecond || util < 0.9 {
		t.Fatalf("queue=%v util=%.2f", q, util)
	}
	if g.randomLoss() != 0 {
		t.Fatalf("loss=%v on a clean link", g.randomLoss())
	}
}

func TestGovernorMeasuresRandomLoss(t *testing.T) {
	var g governor
	l := &link{capacity: 12.5e6, base: 80 * time.Millisecond, loss: 0.02}
	if _, util := l.run(&g, 4, 60*time.Second); util < 0.9 {
		t.Fatalf("random loss must not reduce utilization: %.2f", util)
	}
	if p := g.randomLoss(); p < 0.015 || p > 0.025 {
		t.Fatalf("loss estimate %v", p)
	}
}

// 回归：稀疏流因对端延迟确认而 RTT 虚高，不得被当成排队而限速；其丢包仍需计入估计。
func TestGovernorIgnoresSparseTraffic(t *testing.T) {
	var g governor
	l := &link{capacity: 200e3, base: 80 * time.Millisecond, foreign: 40 * time.Millisecond, loss: 0.02}
	l.run(&g, 4, 20*time.Second)
	if g.cap != 0 {
		t.Fatalf("sparse traffic was capped at %.0f B/s", g.cap)
	}
	if p := g.randomLoss(); p < 0.01 {
		t.Fatalf("loss of sparse traffic ignored: %v", p)
	}
}

// 回归：无线链路的抖动不是排队，既不能限速，也不能妨碍丢包估计（否则冗余不会启用）。
func TestGovernorToleratesJitter(t *testing.T) {
	for _, jitter := range []time.Duration{10 * time.Millisecond, 25 * time.Millisecond, 60 * time.Millisecond} {
		for i := 0; i < 50; i++ { // 误判是小概率事件，单次运行看不出来
			var g governor
			l := &link{capacity: 6e6, base: 60 * time.Millisecond, jitter: jitter, loss: 0.02}
			q, util := l.run(&g, 4, 60*time.Second)
			if util < 0.9 {
				t.Fatalf("jitter=%v run=%d: util=%.2f queue=%v", jitter, i, util, q)
			}
			if p := g.randomLoss(); p < 0.01 {
				t.Fatalf("jitter=%v run=%d: loss estimate %v", jitter, i, p)
			}
		}
	}
}

// 回归：BBR 靠“带宽连续几轮不再增长”判断是否到顶。起步时 RTT 因延迟确认而虚高，若此时按当下的
// 交付速率限速，BBR 会误以为已到瓶颈而提前结束指数增长，此后每 8 个 RTT 才能增长 25%：
// 万兆、80ms 的链路上要 8 秒以上才爬到几百 Mbps。
func TestGovernorLeavesStartupAlone(t *testing.T) {
	var g governor
	lanes := [2]*laneShare{{}, {}}
	g.join(lanes[0])
	g.join(lanes[1])
	now, prev := time.Unix(1000, 0), tcpopt.Info{MSS: 1448, MinRTT: 80 * time.Millisecond, RTT: 80 * time.Millisecond}
	step := func(startup [2]bool, segs uint64, rtt time.Duration) (pace [2]uint64) {
		now = now.Add(50 * time.Millisecond)
		cur := prev
		cur.Delivered, cur.RTT = prev.Delivered+segs, rtt
		for i, l := range lanes {
			cur.Startup = startup[i]
			pace[i] = g.update(now, l, prev, cur)
		}
		prev = cur
		return pace
	}
	const inflated = 120 * time.Millisecond
	both, none := [2]bool{true, true}, [2]bool{}
	step(both, 50, 80*time.Millisecond)
	for i := 0; i < 100; i++ {
		if p := step(both, 50, inflated); p != [2]uint64{} {
			t.Fatalf("lanes capped at %v during startup", p)
		}
	}
	if !g.yieldTo.IsZero() {
		t.Fatal("startup must not be mistaken for competing traffic")
	}
	// 起步结束后排队仍在：照常介入
	var p [2]uint64
	for i := 0; i < 10; i++ {
		p = step(none, 2000, inflated)
	}
	if p[0] == 0 || p[1] == 0 {
		t.Fatalf("governor did not engage after startup: %v", p)
	}
	// 一条 lane 重连后重新起步：它不受限，其余 lane 维持原有上限
	for i := 0; i < 60; i++ {
		if p = step([2]bool{true, false}, 2000, inflated); p[0] != 0 || p[1] == 0 {
			t.Fatalf("step %d: reconnected lane %d, other lane %d", i, p[0], p[1])
		}
	}
}

func TestGovernorYieldsToForeignQueue(t *testing.T) {
	var g governor
	l := &link{capacity: 12.5e6, base: 80 * time.Millisecond}
	l.run(&g, 4, 5*time.Second)
	l.foreign = 60 * time.Millisecond // 其它流量随后占满队列
	for s := range g.lanes {
		g.leave(s)
	}
	l.run(&g, 4, 8*time.Second)
	if g.yieldTo.IsZero() {
		t.Fatal("governor should stop throttling when the queue is not ours")
	}
}

func TestSharesSumToOne(t *testing.T) {
	var g governor
	a, b := &laneShare{}, &laneShare{}
	g.join(a)
	g.join(b)
	for i := 0; i < 50; i++ {
		a.acked, b.acked, g.acked = 1000, 0, 1000
		g.allot()
		if s := a.share + b.share; s < 0.999 || s > 1.001 {
			t.Fatalf("sum=%v", s)
		}
	}
	if b.share < 0.1 || a.share < 0.6 {
		t.Fatalf("a=%v b=%v", a.share, b.share)
	}
	g.leave(b)
	g.allot()
	if a.share < 0.999 {
		t.Fatalf("remaining lane share=%v", a.share)
	}
}

func TestHoldFor(t *testing.T) {
	for rtt, want := range map[time.Duration]time.Duration{0: minHold, 80 * time.Millisecond: 290 * time.Millisecond, time.Second: maxHold} {
		if got := HoldFor(rtt); got != want {
			t.Errorf("rtt=%v hold=%v want %v", rtt, got, want)
		}
	}
}
