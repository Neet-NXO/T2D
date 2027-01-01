package tunnel

import (
	"math"
	"time"

	"t2d/internal/tcpopt"
)

// governor 对同一方向的所有 lane 做聚合速率调节，弥补 BBRv1 的一个已知缺陷：
// 多条并行 BBR 流会各自高估带宽，合计超发，把瓶颈队列长期顶满——既产生大量自造的丢包重传，
// 又让隧道内所有流量背上额外的排队时延。
//
// 做法是观察排队时延（窗口平均 RTT 超出基线的部分）：
//   - 队列积起来后，此时的交付速率就是瓶颈带宽，把总发送速率压到略低于它，直到队列排空；
//   - 排空后贴着瓶颈带宽缓慢上探，适应带宽变化；
//   - 随机丢包不会造成排队，因此不会触发限速——这正是选择 BBR 的意义所在；
//   - 基线取近期各窗口平均 RTT 的最小值，而不是单个样本的最小值，门限再加上实测的抖动，因此无线链路的抖动不会被当成排队；
//   - BBR 起步（STARTUP）且速率仍在增长时不介入：此时的交付速率还不是瓶颈带宽，限速会让 BBR 误判已到顶而提前结束起步；
//   - 如果压速后队列并不下降，说明队列是别的流量造成的，立即放开，由 BBR 自行竞争带宽。
type governor struct {
	lanes   map[*laneShare]struct{}
	start   time.Time
	acked   uint64 // 当前窗口内送达的字节数
	waiting int    // 窗口内观察到发送队列有积压的次数减去没有积压的次数
	rttSum  time.Duration
	rttSq   float64 // RTT 样本平方和（秒²）
	rttN    int
	noise   float64       // 窗口平均 RTT 的标准误差（秒，平滑值）
	calm    [2]float64    // noise 在当前与上一基线周期内的最小值，两者较小者为链路固有抖动
	minRTT  time.Duration // 单个样本的最小 RTT，仅用于确定窗口长度与门限
	minAt   time.Time
	floor   [2]time.Duration // 当前与上一周期内窗口平均 RTT 的最小值，两者较小者为基线
	floorAt time.Time
	cap     float64 // 当前总速率上限（字节/秒），0 为不限
	base    float64 // 队列积压时测得的瓶颈带宽
	seen    int     // 连续观察到排队的窗口数
	drain   int     // 连续处于排空阶段的窗口数
	probe   float64 // 当前上探步长
	yieldTo time.Time

	retrans, segs uint64  // 当前窗口
	lossR, lossS  float64 // 无排队时段内的重传/发送段数（指数衰减）
	lossOn        bool
}

// laneShare 是单条 lane 在当前窗口内的贡献。
type laneShare struct {
	acked   uint64
	share   float64
	startup bool
	peak    float64 // 最高速率
	ref     float64 // 判断是否仍在增长的参照速率
	flat    int     // 有积压却不再增长的窗口数
}

// ramping 报告该 lane 是否仍在探明带宽。
//
// 不能只看 BBR 的状态：BBR 在“应用受限”时不判断是否到顶，而为了让排队留在用户态，
// 写入内核的数据本来就很少，它可能一直停在 STARTUP，以 2.89 倍增益持续超发。
func (l *laneShare) ramping() bool { return l.startup && l.flat < govPlateau }

// limit 是滞留在 STARTUP 的 lane 的速率上限：自身峰值，并定期上探两个窗口。
// 带宽若确有富余，上探时的增长会使它重新进入 ramping，从而解除限制。
func (l *laneShare) limit() float64 {
	if l.flat%govReprobe < 2 {
		return l.peak * 1.5
	}
	return l.peak
}

// observe 在窗口结束时更新增长情况。没有积压时速率只反映业务量，不能说明已到顶。
func (l *laneShare) observe(dt time.Duration, backlogged bool) {
	rate := float64(l.acked) / dt.Seconds()
	l.peak = max(l.peak, rate)
	if rate >= l.ref*1.25 {
		l.ref, l.flat = rate, 0
	} else if backlogged {
		l.flat++
	}
	l.acked = 0
}

const (
	govWindow = 100 * time.Millisecond
	// govMinRate（字节/秒）以下不介入。稀疏流会遇到对端的延迟确认，RTT 虚高约 40ms，
	// 而此时的交付速率只是业务自身的速率而非瓶颈带宽，据此限速会把刚起步的连接掐死。
	govMinRate    = 512 << 10
	govConfirm    = 2  // 连续多少个窗口观察到排队才介入
	govPlateau    = 5  // 连续多少个窗口（每个至少 1 个 RTT）不再增长才算探明带宽
	govNoise      = 4  // 门限中计入的抖动倍数
	govReprobe    = 10 // 滞留在 STARTUP 的 lane 每隔多少个窗口上探一次
	govDrainGain  = 0.90
	govCruiseGain = 0.98
	govProbeMin   = 0.01 // 上探起始步长，之后每个窗口翻倍，直到再次出现排队
	govProbeMax   = 0.25
	govMaxDrain   = 20               // 排空阶段的最长窗口数，超过即认为存在竞争流量
	govYield      = 20 * time.Second // 检测到竞争后放开限速的时长
	govMinRTTAge  = 60 * time.Second
	govFloorSpan  = 20 * time.Second // 基线周期；排空阶段会不断刷新基线，因此自身造成的队列不会混入
	lossHalfLife  = 10 * time.Second
	lossEnter     = 0.0010
	lossLeave     = 0.0002
)

func (g *governor) join(l *laneShare) {
	if g.lanes == nil {
		g.lanes = map[*laneShare]struct{}{}
	}
	g.lanes[l] = struct{}{}
}

func (g *governor) leave(l *laneShare) { delete(g.lanes, l) }

// update 累积一条 lane 的增量，窗口到期时推进状态机，返回该 lane 的速率上限。
// backlogged 表示发送队列中有数据在等待，即速率受限于链路而非业务。
func (g *governor) update(now time.Time, l *laneShare, prev, cur tcpopt.Info, backlogged bool) uint64 {
	if backlogged {
		g.waiting++
	} else {
		g.waiting--
	}
	d := uint64(uint32(cur.Delivered-prev.Delivered)) * uint64(cur.MSS)
	g.acked += d
	l.acked += d
	l.startup = cur.Startup
	g.retrans += cur.Retrans - prev.Retrans
	g.segs += cur.Segments - prev.Segments
	if cur.RTT > 0 {
		g.rttSum += cur.RTT
		g.rttSq += cur.RTT.Seconds() * cur.RTT.Seconds()
		g.rttN++
	}
	if m := cur.MinRTT; m > 0 && (g.minRTT == 0 || m <= g.minRTT || now.Sub(g.minAt) > govMinRTTAge) {
		g.minRTT, g.minAt = m, now
	}
	if g.start.IsZero() {
		g.start = now
	}
	if dt := now.Sub(g.start); dt >= max(govWindow, g.minRTT) && g.rttN > 0 {
		g.observeNoise()
		queued := g.queueing(now, g.rttSum/time.Duration(g.rttN))
		rate := float64(g.acked) / dt.Seconds()
		if queued <= g.threshold() || rate < govMinRate { // 排队期间的丢包多半是拥塞造成的，不计入随机丢包
			decay := math.Exp2(-dt.Seconds() / lossHalfLife.Seconds())
			g.lossR = g.lossR*decay + float64(g.retrans)
			g.lossS = g.lossS*decay + float64(g.segs)
		}
		g.retrans, g.segs = 0, 0
		if dt < 2*time.Second { // 过长的窗口跨越了空闲期，没有参考价值
			g.step(now, rate, queued)
			g.allot()
		} else {
			g.cap, g.seen, g.drain = 0, 0, 0
		}
		for s := range g.lanes {
			s.observe(dt, g.waiting > 0)
		}
		g.waiting = 0
		g.start, g.acked, g.rttSum, g.rttSq, g.rttN = now, 0, 0, 0, 0
	}
	rate := math.Inf(1)
	if g.cap > 0 {
		rate = g.cap * l.share
	}
	if l.startup {
		// 已到顶却仍停在 STARTUP：以它自己的峰值速率为上限，让内核中始终有数据可发，
		// BBR 便不再认为“应用受限”，通常几个 RTT 内就会按正确的带宽退出 STARTUP。
		rate = min(rate, l.limit())
	}
	if l.ramping() || math.IsInf(rate, 1) {
		return 0
	}
	return max(uint64(rate), govMinRate/8)
}

// queueing 更新基线并返回本窗口的排队时延。
func (g *governor) queueing(now time.Time, avg time.Duration) time.Duration {
	if g.floorAt.IsZero() || now.Sub(g.floorAt) > govFloorSpan {
		g.floor[1], g.floor[0], g.floorAt = g.floor[0], avg, now
		g.calm[1], g.calm[0] = g.calm[0], g.noise
		if g.floor[1] == 0 {
			g.calm[1] = g.noise
		}
	}
	g.calm[0] = min(g.calm[0], g.noise)
	g.floor[0] = min(g.floor[0], avg)
	base := g.floor[0]
	if g.floor[1] > 0 {
		base = min(base, g.floor[1])
	}
	return avg - base
}

// allot 按最近的实际交付量分配各 lane 的份额，总和恒为 1。
func (g *governor) allot() {
	// 保底份额让刚建立或刚恢复的 lane 有机会重新参与分担。
	floor := 0.5 / float64(len(g.lanes))
	sum := 0.0
	for s := range g.lanes {
		if g.acked > 0 {
			s.share += (float64(s.acked)/float64(g.acked) - s.share) / 4
		}
		s.share = max(s.share, floor)
		sum += s.share
	}
	for s := range g.lanes {
		s.share /= sum
	}
}

// observeNoise 用窗口内样本的离散程度估计窗口平均值本身的误差。
func (g *governor) observeNoise() {
	if g.rttN < 2 {
		return
	}
	n, mean := float64(g.rttN), g.rttSum.Seconds()/float64(g.rttN)
	e := math.Sqrt(max(g.rttSq/n-mean*mean, 0) / (n - 1))
	if g.noise == 0 {
		g.noise = e
	}
	g.noise += (e - g.noise) / 8
}

// threshold 是判定“瓶颈队列已积起”的排队时延。
//
// 基线是数百个窗口中的最小值，本身就比真实均值低约 3 倍误差；不把抖动计入门限，正常窗口也会时常越线。
// 抖动同样取近期最小值：自造队列的涨落也会让 RTT 离散，但它时有时无；若计入门限，就会容忍更长的队列。
func (g *governor) threshold() time.Duration {
	return max(8*time.Millisecond, g.minRTT/6) + time.Duration(govNoise*min(g.calm[0], g.calm[1])*float64(time.Second))
}

// randomLoss 返回与拥塞无关的丢段率估计，低于门限时返回 0。
func (g *governor) randomLoss() float64 {
	if g.lossS == 0 {
		return 0
	}
	p := g.lossR / (g.lossS + 50) // 先验样本避免少量数据造成误判
	if p > lossEnter {
		g.lossOn = true
	} else if p < lossLeave {
		g.lossOn = false
	}
	if !g.lossOn {
		return 0
	}
	return p
}

func (g *governor) step(now time.Time, rate float64, queued time.Duration) {
	threshold := g.threshold()
	if now.Before(g.yieldTo) {
		return
	}
	for l := range g.lanes {
		if l.ramping() { // 维持现状，直到所有 lane 探明带宽
			g.seen = 0
			return
		}
	}
	if queued > threshold && rate >= govMinRate {
		// 队列非空时交付速率等于瓶颈带宽，取整个阶段的最大值以抵消测量噪声
		if g.seen == 0 {
			g.base = rate
		}
		g.base = max(g.base, rate)
		if g.seen++; g.seen < govConfirm && g.cap == 0 {
			return
		}
		if g.drain++; g.drain > govMaxDrain {
			g.cap, g.seen, g.drain, g.yieldTo = 0, 0, 0, now.Add(govYield)
			return
		}
		g.cap = g.base * govDrainGain
		return
	}
	g.seen = 0
	switch {
	case g.cap > 0 && g.drain > 0:
		g.drain = 0
		g.probe = govProbeMin
		g.cap = g.base * govCruiseGain
	case g.cap > 0:
		if g.cap *= 1 + g.probe; g.cap > 2*max(g.base, rate) {
			g.cap = 0
		}
		g.probe = min(g.probe*2, govProbeMax)
	}
}
