package cpuload

import (
	"testing"
	"time"
)

func TestHysteresisAndQuota(t *testing.T) {
	var m monitor
	at := time.Unix(100, 0)
	s := sample{at: at}
	step := func(idle, self float64) bool { // 4 核，每步 0.5 秒
		at = at.Add(interval)
		s.at = at
		s.total += 200
		s.idle += 200 * idle
		s.self += time.Duration(self * float64(interval))
		m.update(s, 4)
		return m.busy.Load()
	}
	step(1, 0)
	for i := 0; i < 4; i++ {
		if step(0.5, 1) {
			t.Fatal("half idle must not be busy")
		}
	}
	for i := 0; i < 8; i++ {
		step(0.01, 2)
	}
	if !m.busy.Load() {
		t.Fatal("saturated machine not detected")
	}
	for i := 0; i < 8; i++ {
		step(0.15, 2)
	}
	if !m.busy.Load() {
		t.Fatal("must stay busy inside the hysteresis band")
	}
	for i := 0; i < 8; i++ {
		step(0.6, 1)
	}
	if m.busy.Load() {
		t.Fatal("must recover when idle")
	}
	for i := 0; i < 8; i++ {
		step(0.9, 3.95) // 整机空闲，但进程用满了自己的 4 核配额
	}
	if !m.busy.Load() {
		t.Fatal("quota exhaustion not detected")
	}
	at = at.Add(time.Minute)
	if step(0, 4) {
		t.Fatal("stale interval must reset the state")
	}
}

func TestBusyIsCallable(t *testing.T) { _ = Busy() }

func TestSingleProcOnlyUnderLightLoad(t *testing.T) {
	var s scaler
	for i := 0; i < procsCalm; i++ {
		s.step(0.1)
	}
	if !s.single {
		t.Fatal("light load should use a single proc")
	}
	for i := 0; i < 50; i++ {
		if s.step(0.3) {
			t.Fatal("must not flap inside the hysteresis band")
		}
	}
	if !s.step(0.5) || s.single {
		t.Fatal("must scale up on the first busy sample")
	}
	for i := 0; i < 3*procsCalm; i++ { // 间歇性负载：不收回
		if load := 0.1 + float64(i%10)/20; s.step(load) {
			t.Fatal("must not scale down between bursts")
		}
	}
}
