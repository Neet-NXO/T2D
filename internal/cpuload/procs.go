package cpuload

import (
	"os"
	"runtime"
	"time"
)

const (
	procsInterval = 200 * time.Millisecond
	procsGrow     = 0.35 // 占用超过这么多个核时立即放开并行度
	procsShrink   = 0.20 // 低于此值并持续一段时间才收回
	procsCalm     = 15   // 收回前需要连续这么多次采样
)

// Procs 是启动时的并行度（已考虑容器配额）。需要按核数分配资源时用它，而不是随负载变化的 GOMAXPROCS。
var Procs = runtime.GOMAXPROCS(0)

// scaler 决定并行度：低负载时只用一个。
type scaler struct {
	single bool
	calm   int
}

// step 依据本进程占用的核数更新状态，返回是否需要切换。
func (s *scaler) step(cores float64) bool {
	if s.single {
		if cores > procsGrow {
			s.single, s.calm = false, 0
			return true
		}
		return false
	}
	if cores >= procsShrink {
		s.calm = 0
		return false
	}
	if s.calm++; s.calm >= procsCalm {
		s.single = true
		return true
	}
	return false
}

// AdaptProcs 在低负载时把 Go 的并行度降到 1，直到 stop 关闭。
//
// 每来一个包，运行时都会唤醒空闲线程去寻找可做的工作；负载很低时它们几乎总是扑空，
// 却占到全部 CPU 开销的四分之一以上。用户显式设置了 GOMAXPROCS 时不干预。
func AdaptProcs(stop <-chan struct{}) {
	prev, ok := selfTime()
	if !ok || os.Getenv("GOMAXPROCS") != "" || Procs < 2 {
		return
	}
	t := time.NewTicker(procsInterval)
	defer t.Stop()
	defer runtime.SetDefaultGOMAXPROCS()
	var s scaler
	at := time.Now()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		cur, _ := selfTime()
		now := time.Now()
		cores := float64(cur-prev) / float64(now.Sub(at))
		prev, at = cur, now
		if s.step(cores) {
			if s.single {
				runtime.GOMAXPROCS(1)
			} else {
				runtime.SetDefaultGOMAXPROCS()
			}
		}
	}
}
