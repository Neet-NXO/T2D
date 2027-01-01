package lane

import (
	"time"

	"t2d/internal/tcpopt"
)

const (
	rcvMin     = 1 << 20
	rcvMinSpan = 100 * time.Millisecond
	rcvAssumed = 100 * time.Millisecond // 尚未得知 RTT 时的假设值
	rcvSlack   = 10 * time.Millisecond  // 允许常驻的未读积压（按当前速率折算）
	rcvShrink  = 0.8                    // 每个周期的收缩比例；缩得太快会迫使内核丢弃已收到的乱序数据
	rcvGrow    = 1.5
)

// rcvTuner 防止本机处理不过来时数据在内核接收缓冲里堆积。
//
// 窗口需要足够大：单条 lane 的吞吐不超过 窗口/RTT。但本机 CPU 跟不上时，窗口开多大就会被填多满，
// 平白增加几十到几百毫秒时延，而发送端的 RTT 里完全看不到它。
//
// 这里沿用 CoDel 的判据：看一段时间内未读积压的最小值。突发（例如外层重传补齐后集中到达）很快会被读空，
// 最小值为 0；只有处理能力不足时最小值才会一直大于 0，此时收缩窗口，让发送端排队，由那里的 AQM 处理。
//
// 不采用“按实测速率 × RTT 推算窗口”的做法：有丢包时乱序数据在内核中的记账远大于载荷，
// 窗口偏小会压低速率，速率又进一步压低窗口，最终锁死在低速。
type rcvTuner struct {
	enabled bool
	limit   int
	current int
	start   time.Time
	bytes   int
	lowest  int // 本周期内未读积压的最小值
}

func (t *rcvTuner) init(c *Conn, limit int) {
	t.limit, t.current = limit, limit
	t.enabled = limit > rcvMin && tcpopt.SetReceiveBuffer(c.rc, limit)
}

// observe 在每次读取后调用：n 为读到的字节数。
func (t *rcvTuner) observe(c *Conn, now time.Time, n int) {
	if !t.enabled {
		return
	}
	backlog := 0
	if !c.drained {
		backlog = tcpopt.Unread(c.rc)
	}
	if want := t.next(now, n, backlog, time.Duration(c.peerRTT.Load())); want > 0 {
		t.current = want
		tcpopt.SetReceiveBuffer(c.rc, want)
	}
}

// next 推进状态，返回新的缓冲大小；0 表示无需调整。
func (t *rcvTuner) next(now time.Time, n, backlog int, rtt time.Duration) int {
	if t.start.IsZero() {
		t.start, t.lowest = now, backlog
	}
	t.bytes += n
	t.lowest = min(t.lowest, backlog)
	if rtt <= 0 {
		rtt = rcvAssumed
	}
	span := now.Sub(t.start)
	if span < max(rcvMinSpan, 2*rtt) {
		return 0
	}
	allowed := int(float64(t.bytes)/span.Seconds()*rcvSlack.Seconds()) + 128<<10
	lowest := t.lowest
	t.start, t.bytes, t.lowest = now, 0, backlog
	want := t.current
	if lowest > allowed {
		want = max(int(float64(t.current)*rcvShrink), rcvMin)
	} else if lowest < allowed/4 {
		want = min(int(float64(t.current)*rcvGrow), t.limit)
	}
	if want == t.current {
		return 0
	}
	return want
}
