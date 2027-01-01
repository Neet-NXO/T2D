package lane

import (
	"testing"
	"time"
)

func TestReceiveBufferShrinksOnlyOnStandingBacklog(t *testing.T) {
	const limit, rtt, tick = 64 << 20, 80 * time.Millisecond, 5 * time.Millisecond
	tu := rcvTuner{enabled: true, limit: limit, current: limit}
	now := time.Unix(0, 0)
	run := func(d time.Duration, backlog func(e time.Duration) int) {
		for e := time.Duration(0); e < d; e += tick {
			now = now.Add(tick)
			if w := tu.next(now, 1<<20, backlog(e), rtt); w > 0 { // 约 1.6Gbps
				tu.current = w
			}
		}
	}
	// 外层重传补齐后集中到达：积压很大，但每次都会被读空
	run(3*time.Second, func(e time.Duration) int { return max(0, 40<<20-int(e%(2*rtt)/tick)*(8<<20)) })
	if tu.current != limit {
		t.Fatalf("bursts shrank the window to %d", tu.current)
	}
	// 本机处理不过来：积压始终接近窗口大小
	run(6*time.Second, func(time.Duration) int { return tu.current / 2 })
	if tu.current > 8<<20 {
		t.Fatalf("standing backlog not drained, window %d", tu.current)
	}
	// 恢复后迅速回到上限，不会锁死
	run(3*time.Second, func(time.Duration) int { return 0 })
	if tu.current != limit {
		t.Fatalf("window did not recover: %d", tu.current)
	}
}
