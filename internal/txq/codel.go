package txq

import "math"

// codel 是 RFC 8289 的控制律：只要排队时延持续超过 target 达到 interval，就开始在队头丢包，
// 并按 1/sqrt(n) 加快，直到时延回落。
//
// 对隧道而言它的作用是“把真实的拥塞信号还给内层 TCP”：外层 TCP 可靠，内层永远看不到丢包，
// 若没有这一层，内层会一直加窗，直到把所有缓冲区填满（bufferbloat）。
type codel struct {
	firstAbove int64
	dropNext   int64
	count      uint32
	lastCount  uint32
	dropping   bool
}

func (c *codel) law(t int64, interval int64) int64 {
	return t + int64(float64(interval)/math.Sqrt(float64(c.count)))
}

// above 判断队头包是否应视为“持续超标”。
func (c *codel) above(now, sojourn, target, interval int64, backlog int) bool {
	if sojourn < target || backlog <= 2*1500 {
		c.firstAbove = 0
		return false
	}
	if c.firstAbove == 0 {
		c.firstAbove = now + interval
		return false
	}
	return now >= c.firstAbove
}

// drop 返回队头包是否应丢弃；每次丢弃后调用方应对新的队头再次询问。
func (c *codel) drop(now, sojourn, target, interval int64, backlog int) bool {
	over := c.above(now, sojourn, target, interval, backlog)
	if c.dropping {
		if !over {
			c.dropping = false
			return false
		}
		if now >= c.dropNext {
			c.count++
			c.dropNext = c.law(c.dropNext, interval)
			return true
		}
		return false
	}
	if !over {
		return false
	}
	c.dropping = true
	// 若刚离开丢包状态不久，沿用之前的丢包频率，避免重新慢慢爬升。
	delta := c.count - c.lastCount
	if delta > 1 && now-c.dropNext < 16*interval {
		c.count = delta
	} else {
		c.count = 1
	}
	c.lastCount = c.count
	c.dropNext = c.law(now, interval)
	return true
}
