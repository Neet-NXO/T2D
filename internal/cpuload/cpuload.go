// Package cpuload 判断本机 CPU 是否已接近饱和。
//
// 纠错冗余是用 CPU 换时延；当 CPU 本身成为瓶颈时，它只会拉低吞吐，应当主动让位。
package cpuload

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

const (
	interval   = 500 * time.Millisecond
	enterBusy  = 0.10 // 空闲比例低于此值进入繁忙
	leaveBusy  = 0.30 // 空闲比例高于此值才离开繁忙
	enterCount = 2    // 进入繁忙所需的连续采样数：反应要快，否则吞吐已经受损
	leaveCount = 6    // 离开繁忙所需的连续采样数：恢复要慢，避免来回切换
)

// sample 是一次累计 CPU 时间采样（单位任意，只用比值）。
type sample struct {
	total, idle float64       // 整机
	self        time.Duration // 本进程
	at          time.Time
}

type monitor struct {
	mu   sync.Mutex
	next atomic.Int64
	prev sample
	run  int // 连续满足切换条件的采样数
	busy atomic.Bool
}

var global monitor

// Busy 报告本机 CPU 是否饱和。采样按需进行且限频，不调用就没有任何开销。
func Busy() bool {
	m := &global
	now := time.Now()
	if t := m.next.Load(); now.UnixNano() >= t && m.next.CompareAndSwap(t, now.Add(interval).UnixNano()) {
		if s, ok := read(now); ok {
			m.update(s, runtime.GOMAXPROCS(0))
		}
	}
	return m.busy.Load()
}

func (m *monitor) update(s sample, procs int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev := m.prev
	m.prev = s
	wall := s.at.Sub(prev.at)
	if prev.at.IsZero() || wall <= 0 || wall > 5*time.Second || s.total <= prev.total {
		m.run = 0 // 首次采样或间隔过久：没有参考价值
		m.busy.Store(false)
		return
	}
	idle := (s.idle - prev.idle) / (s.total - prev.total)
	// 容器有 CPU 配额时整机看起来空闲，但本进程已用满配额（GOMAXPROCS 会反映配额）。
	idle = min(idle, 1-float64(s.self-prev.self)/float64(wall)/float64(procs))
	busy := m.busy.Load()
	need := enterCount
	if busy {
		need = leaveCount
	}
	if (busy && idle > leaveBusy) || (!busy && idle < enterBusy) {
		m.run++
	} else {
		m.run = 0
	}
	if m.run >= need {
		m.busy.Store(!busy)
		m.run = 0
	}
}
