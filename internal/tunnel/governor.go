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
//   - 排空后略低于瓶颈带宽巡航一段时间，使绝大部分时间没有排队，再加速上探以适应带宽变化；
//   - 随机丢包不会造成排队，因此不会触发限速——这正是选择 BBR 的意义所在；
//   - 基线取近期各窗口平均 RTT 的最小值，而不是单个样本的最小值，门限再加上实测的抖动，因此无线链路的抖动不会被当成排队；
//   - BBR 起步（STARTUP）且速率仍在增长时不介入：此时的交付速率还不是瓶颈带宽，限速会让 BBR 误判已到顶而提前结束起步；
//   - 如果压速后队列并不下降，说明队列是别的流量造成的，立即放开，由 BBR 自行竞争带宽。
type governor struct {
	lanes    map[*laneShare]struct{}
	start    time.Time
	acked    uint64 // 当前窗口内送达的字节数
	waiting  int    // 窗口内观察到发送队列有积压的次数减去没有积压的次数
	rttSum   time.Duration
	rttSq    float64 // RTT 样本平方和（秒²）
	rttN     int
	noise    float64       // 窗口平均 RTT 的标准误差（秒，平滑值）
	calm     [2]float64    // noise 在当前与上一基线周期内的最小值，两者较小者为链路固有抖动
	minRTT   time.Duration // 单个样本的最小 RTT，仅用于确定窗口长度与门限
	minAt    time.Time
	floor    [2]time.Duration // 当前与上一周期内窗口平均 RTT 的最小值，两者较小者为基线
	floorAt  time.Time
	cap      float64       // 当前总速率上限（字节/秒），0 为不限
	base     float64       // 队列积压时测得的瓶颈带宽
	dwell    time.Time     // 在此之前保持巡航，不上探
	recent   [2]float64    // 最近两个窗口的上限，用于与滞后约 1 个 RTT 的交付速率比较
	measured bool          // base 取自本次排队期间的测量
	coarse   bool          // 正在排空起步时的超发
	verify   bool          // base 与此前相差较大，排空后需立即核实
	total    growth        // 整个方向的速率增长情况
	foreign  int           // 连续多少次发现排队并非自己造成
	seen     int           // 连续观察到排队的窗口数
	drain    int           // 连续处于排空阶段的窗口数
	probe    float64       // 加速上探的当前步长，0 表示不在加速
	pulse    int           // 试探脉冲剩余的观察窗口数
	best     float64       // 脉冲期间的最高交付速率
	swell    time.Duration // 脉冲期间的最长排队
	rest     time.Duration // 满载巡航、没有排队时 RTT 高出基线的部分
	restN    int
	spare    float64 // 上个窗口没有用满的带宽
	yieldTo  time.Time

	congested     time.Time // 最近一次观察到排队
	retrans, segs uint64    // 当前窗口
	lossR, lossS  float64   // 无排队时段内的重传/发送段数（指数衰减）
	lossOn        bool
}

// laneShare 是单条 lane 在当前窗口内的贡献。
type laneShare struct {
	acked    uint64
	span     time.Duration // acked 对应的时长：各 lane 的采样时刻与窗口边界不对齐，必须各自计时
	at       time.Time     // 最近一次采样
	share    float64
	size     float64 // 平均段长（字节）
	startup  bool    // BBR 处于 STARTUP
	settled  bool    // 已探明带宽
	reserved bool    // 只承载小包：流量稀疏，既不占速率份额，也不能用它的 RTT 判断排队
	growth   growth
	peak     float64 // 最高速率
}

// ramping 报告该 lane 是否仍在探明带宽。
//
// 不能只看 BBR 的状态：BBR 在“应用受限”时不判断是否到顶，而为了让排队留在用户态，
// 写入内核的数据本来就很少，它可能一直停在 STARTUP，以 2.89 倍增益持续超发。
func (l *laneShare) ramping() bool { return l.startup && !l.settled && !l.reserved }

// limit 是滞留在 STARTUP 的 lane 的速率上限：自身峰值，并定期上探两个窗口。
// 带宽若确有富余，上探时的增长会使它重新进入 ramping，从而解除限制。
func (l *laneShare) limit() float64 {
	if l.growth.flat%govReprobe < 2 {
		return l.peak * 1.5
	}
	return l.peak
}

// segment 更新并返回平均段长。写入较小时许多段并不满长，按 MSS 折算会高估速率两成以上。
func (l *laneShare) segment(prev, cur tcpopt.Info) float64 {
	n, bytes := cur.Segments-prev.Segments, cur.Sent-prev.Sent
	switch {
	case cur.Sent == 0:
		return float64(cur.MSS)
	case n == 0 || cur.Segments < prev.Segments || cur.Sent < prev.Sent:
	case l.size == 0:
		l.size = float64(bytes) / float64(n)
	default:
		l.size += (float64(bytes)/float64(n) - l.size) / 4
	}
	return l.size
}

// rate 是当前窗口内的交付速率。
func (l *laneShare) rate() float64 {
	if l.span <= 0 {
		return 0
	}
	return float64(l.acked) / l.span.Seconds()
}

// growth 依据速率是否仍在明显增长判断带宽是否已探明。
type growth struct {
	ref  float64 // 参照速率
	flat int     // 有积压却不再增长的窗口数
}

// observe 记录一个窗口。没有积压时速率只反映业务量，不能说明已到顶；weight 是本窗口作为证据的分量。
func (w *growth) observe(rate float64, weight int) (grew bool) {
	if rate >= w.ref*1.25 {
		w.ref, w.flat = rate, 0
		return true
	}
	w.flat += weight
	return false
}

const (
	govWindow = 100 * time.Millisecond
	// govMinRate（字节/秒）以下不介入。稀疏流会遇到对端的延迟确认，RTT 虚高约 40ms，
	// 而此时的交付速率只是业务自身的速率而非瓶颈带宽，据此限速会把刚起步的连接掐死。
	govMinRate    = 512 << 10
	govMaxLossy   = 250 << 20              // 有随机丢包时，速率（字节/秒）高于此值便不介入
	govConfirm    = 2                      // 连续多少个窗口观察到排队才介入
	govPlateau    = 3                      // 连续多少个窗口（每个至少 1 个 RTT）不再增长才算探明带宽
	govNoise      = 4                      // 门限中计入的抖动倍数
	govReprobe    = 10                     // 滞留在 STARTUP 的 lane 每隔多少个窗口上探一次
	govDrainMin   = 0.50                   // 排空时最多降到瓶颈带宽的这一比例
	govDrainStart = 0.35                   // 起步超发后的排空比例，与 BBR 的 DRAIN 阶段相同
	govDrainMax   = 0.95                   // 排空时至少降到这一比例
	govDrainTime  = 250 * time.Millisecond // 期望在这么长时间内排空队列
	govForeign    = 3                      // 连续多少次发现排队并非自己造成，就放开限速
	govDwell      = 3 * time.Second        // 排空后保持无队列巡航的时长；上探必然产生少量排队，不宜频繁
	delayedAck    = 40 * time.Millisecond  // 对端延迟确认最多使 RTT 虚高这么多
	govDense      = 16 * 1448              // 延迟确认时限内每条 lane 至少送达这么多字节才算密集
	govCruiseGain = 0.98
	govPulse      = 0.05 // 试探脉冲的幅度
	govProbeMin   = 0.01 // 加速上探的起始步长，之后每个窗口翻倍，直到再次出现排队
	govProbeMax   = 0.25
	govMaxDrain   = 20               // 排空阶段的最长窗口数，超过即认为存在竞争流量
	govYield      = 20 * time.Second // 检测到竞争后放开限速的时长
	govMinRTTAge  = 60 * time.Second
	govFloorSpan  = 20 * time.Second // 基线周期；排空阶段会不断刷新基线，因此自身造成的队列不会混入
	lossHalfLife  = 10 * time.Second
	lossSettle    = 500 * time.Millisecond // 排队结束后至少经过这么久，重传才算作随机丢包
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
	d := uint64(float64(uint32(cur.Delivered-prev.Delivered)) * l.segment(prev, cur))
	g.acked += d
	if !l.at.IsZero() { // 首个样本没有对应的时长
		l.acked += d
		l.span += now.Sub(l.at)
	}
	l.at = now
	l.startup = cur.Startup
	g.retrans += cur.Retrans - prev.Retrans
	g.segs += cur.Segments - prev.Segments
	if cur.RTT > 0 && !l.reserved {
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
		rate := 0.0
		for s := range g.lanes {
			rate += s.rate()
		}
		// 排队期间的丢包多半是拥塞造成的，不计入随机丢包。溢出的数据要过几个 RTT 才陆续重传，因此排空后还要再等一会，
		// 否则起步时的一次溢出就会让无损链路误入有损模式，平白增加冗余和时延。
		if queued > g.threshold(rate) && rate >= govMinRate {
			g.congested = now
		}
		decay := math.Exp2(-dt.Seconds() / lossHalfLife.Seconds())
		if now.Sub(g.congested) <= max(lossSettle, 4*g.minRTT) {
			g.lossR *= decay // 排队期间无法测量，旧结论逐渐失效，以免一直沿用而无从纠正
		} else {
			g.lossR = g.lossR*decay + float64(g.retrans)
			g.lossS = g.lossS*decay + float64(g.segs)
		}
		g.retrans, g.segs = 0, 0
		g.settle(rate, queued)
		if dt < 2*time.Second {
			g.step(now, rate, queued)
			g.allot(rate)
		} else { // 过长的窗口跨越了空闲期，没有参考价值
			g.resume(now)
		}
		for s := range g.lanes {
			s.acked, s.span = 0, 0
		}
		g.waiting = 0
		g.spare = max(0, g.cap-rate)
		g.start, g.acked, g.rttSum, g.rttSq, g.rttN = now, 0, 0, 0, 0
	}
	if l.reserved {
		return 0
	}
	rate := math.Inf(1)
	if g.cap > 0 {
		share := l.share
		if share == 0 { // 刚加入，尚未分配
			share = 1 / float64(len(g.lanes))
		}
		rate = g.cap * share
		if g.lossOn {
			// 随机丢包会让各 lane 频繁地短暂停顿；没有队列垫底时，空出的带宽必须由其它 lane 立即补上。
			// 各 lane 都会拿到这部分，合计可能超发，因此无损链路上不这样做
			rate += g.spare
		}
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

// settle 更新各 lane 是否已探明带宽。
func (g *governor) settle(rate float64, queued time.Duration) {
	weight, standing := 0, queued > g.threshold(rate) && g.dense(rate)
	if standing || g.waiting > 0 { // 超发严重时数据全部堆在瓶颈处，发送队列反而可能是空的
		weight = 1
	}
	// 以整个方向的速率为准：带宽到顶后 lane 之间仍会此消彼长，单条 lane 的增长不代表还有余量
	before, ref := g.total.flat, g.total.ref
	grew := g.total.observe(rate, weight)
	if standing && rate < 1.5*ref { // 已有真实排队且增长放缓，足以断定到顶；再等下去瓶颈队列就会溢出
		grew, g.total.flat = false, max(g.total.flat, before, govPlateau)
	}
	reached := before < govPlateau && g.total.flat >= govPlateau
	for l := range g.lanes {
		r := l.rate()
		l.peak = max(l.peak, r)
		l.growth.observe(r, weight)
		if grew {
			l.settled = false
		} else if reached || l.growth.flat >= govPlateau { // 后者针对中途重连的 lane
			l.settled = true
		}
	}
}

// starting 报告是否有 lane 处于 BBR 的 STARTUP。此时队列增长极快，多等一个窗口就可能溢出。
func (g *governor) starting() bool {
	for l := range g.lanes {
		if l.startup && !l.reserved {
			return true
		}
	}
	return false
}

// dense 报告流量是否密集到不会受对端延迟确认影响。延迟确认只发生在稀疏流上，会使 RTT 虚高约 40ms；
// 每条 lane 在这段时间内有十几个段时，ACK 会被及时触发，RTT 升高就只可能来自排队。
func (g *governor) dense(rate float64) bool {
	return rate*delayedAck.Seconds() >= float64(len(g.lanes)*govDense)
}

// allot 按最近的实际交付量分配各 lane 的份额，总和恒为 1。
func (g *governor) allot(rate float64) {
	// 保底份额让刚建立或刚恢复的 lane 有机会重新参与分担。
	floor := 0.5 / float64(len(g.lanes))
	sum := 0.0
	for s := range g.lanes {
		if s.reserved {
			s.share = 0
			continue
		}
		if rate > 0 {
			s.share += (s.rate()/rate - s.share) / 4
		}
		s.share = max(s.share, floor)
		sum += s.share
	}
	for s := range g.lanes {
		if sum > 0 {
			s.share /= sum
		}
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
// 平时从严判断，避免误伤。两种情况改用灵敏的门限，不把队列养大：正在排空；或已经限速、
// 发送队列有积压、交付速率却明显低于上限——这只可能是瓶颈带宽不足。反之若交付速率等于上限，
// 排队就不可能是自己造成的，RTT 升高只是抖动。
//
// 基线是数百个窗口中的最小值，本身就比真实均值低约 3 倍误差；不把抖动计入门限，正常窗口也会时常越线。
// 抖动同样取近期最小值：自造队列的涨落也会让 RTT 离散，但它时有时无；若计入门限，就会容忍更长的队列。
func (g *governor) threshold(rate float64) time.Duration {
	strict := max(8*time.Millisecond, g.minRTT/6) + g.jitter()
	if g.cap == 0 {
		return strict
	}
	// 已经限速：满载时分段与确认的开销、以及抖动本身都会使平均 RTT 高于基线，以巡航时的水平为起点
	// 有随机丢包时，加速上探期间速率跟不上上限多半是 BBR 还没来得及响应，不足为凭
	if g.drain > 0 || g.waiting > 0 && rate < 0.95*g.cap && !(g.probe > 0 && g.lossOn) {
		strict = max(3*time.Millisecond, g.minRTT/32) + g.jitter()
	}
	return strict + min(g.rest, g.jitter()+5*time.Millisecond)
}

// jitter 是门限中为链路抖动预留的余量。
func (g *governor) jitter() time.Duration {
	return time.Duration(govNoise * min(g.calm[0], g.calm[1]) * float64(time.Second))
}

func (g *governor) lossRate() float64 {
	return g.lossR / (g.lossS + 50) // 先验样本避免少量数据造成误判
}

// randomLoss 返回与拥塞无关的丢段率估计，低于门限时返回 0。
func (g *governor) randomLoss() float64 {
	if g.lossS == 0 {
		return 0
	}
	p := g.lossRate()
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
	if now.Before(g.yieldTo) {
		return
	}
	for l := range g.lanes {
		if l.ramping() { // 维持现状，直到所有 lane 探明带宽
			g.seen = 0
			return
		}
	}
	// 数 Gbps 且有丢包时，瓶颈多半是处理器而不是链路，RTT 的波动也主要来自调度，不能据此判断排队
	if max(rate, g.base) > govMaxLossy && g.lossRate() > lossEnter/2 {
		g.cap, g.base, g.seen, g.drain, g.probe, g.pulse, g.coarse = 0, 0, 0, 0, 0, 0, false
		return
	}
	if queued <= g.threshold(rate) || rate < govMinRate {
		g.cruise(now, rate, queued)
		return
	}
	limit := max(g.recent[0], g.recent[1])
	g.recent[1], g.recent[0] = g.recent[0], g.cap
	// 队列非空时交付速率等于瓶颈带宽。限速约 1 个 RTT 后才会影响交付速率，因此只取最初两个窗口的均值；
	// 取最大值会把测量噪声算进去，使上限高于链路带宽，队列永远排不空。
	switch g.seen++; {
	case g.seen == 1:
		// 交付速率达到了上限，就不能说明带宽变小，不得据此下调，否则抖动会使它越调越低
		if g.measured = g.cap == 0 || rate < 0.95*g.cap; g.measured {
			g.coarse = g.cap == 0 && g.starting()
			g.verify = g.cap == 0 || math.Abs(rate/g.base-1) > 0.1
			g.base = rate
		} else {
			g.base = max(0.98*g.base, min(rate, g.base)) // 也可能是上限略高于瓶颈带宽，缓慢积起了队列
		}
	case g.seen == 2 && g.measured:
		g.base = (g.base + rate) / 2
	case g.drain > 0 && rate > 1.05*g.base:
		g.base = rate // 有排队时交付速率不可能超过瓶颈带宽，说明此前低估了
	case g.drain >= 3 && rate < 0.95*limit && g.waiting > 0:
		g.base = max(rate, 0.9*g.base) // 上限仍高于瓶颈带宽，重新测量
	case g.drain >= 3 && rate < 1.03*limit:
		// 瓶颈处若有我们的队列，交付速率会高于上限；二者相等说明队列已空，偏高的 RTT 来自抖动或其它流量
		g.drain, g.seen = 0, 0
		if g.foreign++; g.foreign >= govForeign {
			g.cap, g.foreign, g.yieldTo = 0, 0, now.Add(govYield)
			return
		}
		g.cap, g.probe, g.pulse = g.base*govCruiseGain, govProbeMin, 0
		return
	}
	if g.seen < govConfirm && g.cap == 0 && !(g.starting() && g.dense(rate)) {
		return
	}
	if g.drain++; g.drain > govMaxDrain {
		g.cap, g.seen, g.drain, g.yieldTo = 0, 0, 0, now.Add(govYield)
		return
	}
	// 队列越长降得越多，力求一两个 RTT 内排空；期间链路由队列中的数据填满，不损失吞吐
	gain := 1 - float64(queued)/float64(max(govDrainTime, 2*g.minRTT))
	gain = min(max(gain, govDrainMin), govDrainMax)
	if g.coarse { // 起步时约有 2.89 倍的数据已在路上，眼下的队列只是开头，必须立即按对应比例减速
		gain = govDrainStart
	}
	g.cap = g.base * gain
}

// resume 在空闲后重新开始。已测得的瓶颈带宽大多仍然有效：沿用它并立即上探核实，
// 否则每次突发都要重新超发一遍，把瓶颈队列灌满。
func (g *governor) resume(now time.Time) {
	g.seen, g.drain, g.coarse = 0, 0, false
	if g.cap > 0 {
		g.cap, g.probe, g.pulse, g.dwell = g.base*govCruiseGain, 0, 0, now
	}
	g.recent = [2]float64{g.cap, g.cap}
}

// cruise 处理没有排队的窗口：刚排空则进入巡航，巡航期满则上探。
//
// 上探分两步。先用一个窗口的小幅脉冲试探，随即回到巡航，等约 1 个 RTT 后看交付速率是否跟着上升：
// 没有上升说明带宽未变，这一次只多出几毫秒的排队；确有富余才连续加速。
func (g *governor) cruise(now time.Time, rate float64, queued time.Duration) {
	g.seen = 0
	if g.drain > 0 && rate > g.base {
		g.base = rate // 排空期间交付得比估计更快，说明此前低估了带宽
	}
	switch {
	case g.cap == 0:
	case g.drain > 0:
		g.drain, g.foreign, g.pulse = 0, 0, 0
		g.cap, g.probe = g.base*govCruiseGain, 0
		g.dwell = now.Add(govDwell)
		if g.verify { // 刚起步或带宽骤降时的测量不够准，先加速上探一次核实，再长时间巡航
			g.verify, g.probe = false, govProbeMin
		}
		g.coarse = false
	case g.probe > 0:
		if rate < 0.7*g.cap { // 业务量不足，或 BBR 还没跟上：上限没有起作用，不能据此认为还有余量
			break
		}
		if g.cap *= 1 + g.probe; g.cap > 2*max(g.base, rate) {
			g.cap, g.probe = 0, 0
			break
		}
		g.probe = min(g.probe*2, govProbeMax)
	case g.pulse > 0:
		g.cap = g.base * govCruiseGain
		g.best, g.swell = max(g.best, rate), max(g.swell, queued)
		if g.pulse--; g.pulse > 0 {
			break
		}
		// 带宽没有变化时，脉冲必然换来约 5ms 排队；有富余时速率上升而 RTT 不变
		if g.best > 1.01*g.base && g.swell < g.rest+2*time.Millisecond+g.jitter() {
			g.base, g.probe = g.best, govProbeMin
		} else {
			g.dwell = now.Add(govDwell)
		}
	case !now.Before(g.dwell) && g.waiting > 0 && g.lossOn:
		g.probe = govProbeMin // 有随机丢包时各 lane 来不及响应短促的脉冲，直接加速上探
	case !now.Before(g.dwell) && g.waiting > 0:
		g.cap, g.pulse, g.best, g.swell = g.base*(1+govPulse), 3, 0, 0
	case rate > 0.9*g.cap:
		g.restN = min(g.restN+1, 16)
		g.rest += (queued - g.rest) / time.Duration(g.restN)
	}
	g.recent = [2]float64{g.cap, g.cap}
}
