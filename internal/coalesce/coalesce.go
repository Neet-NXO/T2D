// Package coalesce 合并密集到达的数据，减少协程唤醒次数。
package coalesce

import "time"

const (
	// pause 是一次歇息的时长，也是它给数据报增加的时延上限（平均约一半）。
	pause = 250 * time.Microsecond
	// minBatch：歇息期间预计至少会到达这么多个包才值得歇，否则只增加时延而省不下唤醒。
	minBatch = 2
	// maxBatch：一次已经读到这么多包时，批量已足够大，不必再歇。
	maxBatch = 16
	window   = 20 * time.Millisecond // 到达速率的统计周期
)

// Reader 让密集到达的包成批唤醒读协程，而不是每个包唤醒一次。
//
// 中等速率下 CPU 主要花在线程唤醒和切换上，而不是加密或复制。稀疏流（游戏、语音、交互）达不到门槛，
// 不会增加任何时延。
type Reader struct {
	start time.Time
	count int
	dense bool
}

// observe 记录一次读取，返回是否值得歇一会再读。
func (c *Reader) observe(now time.Time, packets int) bool {
	c.count += packets
	if d := now.Sub(c.start); d >= window {
		c.dense = d < 5*window && float64(c.count)*pause.Seconds() >= minBatch*d.Seconds()
		c.start, c.count = now, 0
	}
	return c.dense && packets > 0 && packets < maxBatch
}

// Pause 在处理完一批数据报之后调用。
func (c *Reader) Pause(packets int) {
	if c.observe(time.Now(), packets) {
		time.Sleep(pause)
	}
}
