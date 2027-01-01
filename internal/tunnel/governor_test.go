package tunnel

import (
	"math"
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
	now      time.Time // 多次 run 之间连续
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
	if l.now.IsZero() {
		l.now = time.Unix(1000, 0)
	}
	var qsum, delivered float64
	frac := make([]float64, lanes) // 不足一段的部分留到下次，避免低速时取整误差
	n := 0
	for e := time.Duration(0); e < d; e += tick {
		l.now = l.now.Add(tick)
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
			frac[i] += out / float64(lanes) / mss
			segs := math.Floor(frac[i])
			frac[i] -= segs
			cur.MSS, cur.RTT, cur.MinRTT = mss, rtt, l.base
			cur.Delivered += uint64(segs)
			cur.Segments += uint64(segs)
			cur.Sent += uint64(segs) * mss
			for s := 0; s < int(segs); s++ {
				if rand.Float64() < l.loss {
					cur.Retrans++
				}
			}
			pace[i] = g.update(l.now, shares[i], prev[i], cur, true)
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
	now := time.Unix(1000, 0)
	prev := [2]tcpopt.Info{}
	// step 推进 50ms；segs 为各 lane 在此期间送达的段数。流量稀疏时 RTT 因延迟确认虚高，到顶后因排队升高
	full := 5000.0
	step := func(startup [2]bool, segs [2]float64, backlogged bool) (pace [2]uint64) {
		now = now.Add(50 * time.Millisecond)
		for i, l := range lanes {
			cur := prev[i]
			cur.MSS, cur.MinRTT, cur.RTT = 1448, 80*time.Millisecond, 80*time.Millisecond
			if sparse, limited := segs[i] < 16, segs[1] >= full; prev[i].MSS != 0 && (sparse || limited) {
				cur.RTT = 120 * time.Millisecond
			}
			cur.Delivered += uint64(segs[i])
			cur.Startup = startup[i]
			pace[i] = g.update(now, l, prev[i], cur, backlogged)
			prev[i] = cur
		}
		return pace
	}
	both := [2]bool{true, true}
	// 业务量不大，RTT 因延迟确认虚高：无论持续多久都不限速，也不得误认为有竞争流量
	for i := 0; i < 200; i++ {
		if p := step(both, [2]float64{11, 11}, false); p != [2]uint64{} {
			t.Fatalf("sparse lanes capped at %v during startup", p)
		}
	}
	// 随后满载，速率指数增长
	n := 14.0
	for ; n < full; n *= 1.3 {
		if p := step(both, [2]float64{n, n}, true); p != [2]uint64{} {
			t.Fatalf("growing lanes capped at %v", p)
		}
	}
	if !g.yieldTo.IsZero() {
		t.Fatal("startup must not be mistaken for competing traffic")
	}
	// 不再增长而排队仍在：即使 BBR 仍停留在 STARTUP 也要介入，且上限贴近真实带宽
	var p [2]uint64
	for i := 0; i < 2*govPlateau+8; i++ {
		p = step(both, [2]float64{n, n}, true)
	}
	if real := n * 1448 * 20; float64(p[0]) < real*0.3 || float64(p[0]) > real || p[1] == 0 {
		t.Fatalf("stuck in startup: capped at %v, lane bandwidth %.0f", p, real)
	}
	// 只有一条 lane 滞留在 STARTUP 且没有排队：仍以其峰值为上限促使它退出，退出后立即撤销
	free := &governor{}
	l := &laneShare{startup: true, settled: true, peak: 1e7, growth: growth{flat: govPlateau}}
	free.join(l)
	at := time.Unix(2000, 0)
	in := tcpopt.Info{MSS: 1448, RTT: 80 * time.Millisecond, MinRTT: 80 * time.Millisecond, Startup: true}
	if got := free.update(at, l, in, in, true); got != 1e7 {
		t.Fatalf("lane stuck in startup: pace %d, want its peak", got)
	}
	in.Startup = false
	if got := free.update(at, l, in, in, true); got != 0 {
		t.Fatalf("pace %d after startup, want none", got)
	}
	// 一条 lane 重连后重新起步：增长期间不受限，其余 lane 维持原有上限
	g.leave(lanes[0])
	lanes[0], prev[0] = &laneShare{}, tcpopt.Info{}
	g.join(lanes[0])
	for m := 10.0; m < n; m *= 1.3 {
		if p = step([2]bool{true, false}, [2]float64{m, n}, true); p[0] != 0 || p[1] == 0 {
			t.Fatalf("reconnected lane capped at %d, other lane %d", p[0], p[1])
		}
	}
}

// 回归：停留在 STARTUP 的 lane 以自身峰值为上限，但带宽变大后必须能涨上去，不得被锁死在旧峰值。
func TestStuckStartupLaneStillGrows(t *testing.T) {
	var g governor
	l := &laneShare{}
	g.join(l)
	now, in, pace := time.Unix(1000, 0), tcpopt.Info{MSS: 1448, RTT: 40 * time.Millisecond, MinRTT: 40 * time.Millisecond, Startup: true}, uint64(0)
	capacity, rate := 2e6, 2e6
	run := func(d time.Duration) {
		for e := time.Duration(0); e < d; e += 50 * time.Millisecond {
			now = now.Add(50 * time.Millisecond)
			rate = min(rate*2, capacity) // BBR 在 STARTUP 中每个 RTT 翻倍
			if pace > 0 {
				rate = min(rate, float64(pace))
			}
			prev := in
			in.Delivered += uint64(rate * 0.05 / 1448)
			pace = g.update(now, l, prev, in, true)
		}
	}
	run(5 * time.Second)
	if pace == 0 {
		t.Fatal("lane that stopped growing should be limited to its peak")
	}
	capacity = 200e6
	run(8 * time.Second)
	if rate < 0.9*capacity {
		t.Fatalf("lane locked at %.0f B/s, path offers %.0f", rate, capacity)
	}
}

// 空闲后再次满载时沿用已测得的带宽，不重新超发；带宽若变大，应能很快涨上去。
func TestGovernorRemembersCapacityAcrossIdle(t *testing.T) {
	var g governor
	l := &link{capacity: 12.5e6, base: 80 * time.Millisecond}
	l.run(&g, 4, 20*time.Second)
	base := g.base
	idle := &laneShare{}
	for s := range g.lanes {
		g.leave(s)
	}
	g.join(idle)
	in := tcpopt.Info{MSS: 1448, RTT: l.base, MinRTT: l.base}
	l.now = l.now.Add(10 * time.Second)
	g.update(l.now, idle, in, in, false)
	if g.cap < 0.9*base || g.cap > base {
		t.Fatalf("cap %.0f after idle, measured capacity %.0f", g.cap, base)
	}
	g.leave(idle)
	l.capacity *= 4
	if _, util := l.run(&g, 4, 10*time.Second); util < 0.9 { // 统计后半程：5 秒内应已跟上
		t.Fatalf("utilization %.2f after the path got faster", util)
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
		a.acked, a.span = 1000, time.Second
		g.allot(1000)
		if s := a.share + b.share; s < 0.999 || s > 1.001 {
			t.Fatalf("sum=%v", s)
		}
	}
	if b.share < 0.1 || a.share < 0.6 {
		t.Fatalf("a=%v b=%v", a.share, b.share)
	}
	g.leave(b)
	g.allot(1000)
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
