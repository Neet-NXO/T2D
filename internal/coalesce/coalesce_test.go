package coalesce

import (
	"testing"
	"time"
)

func TestReaderOnlyForDenseTraffic(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gap     time.Duration
		packets int
		want    bool
	}{
		{"voice, 50 pps", 20 * time.Millisecond, 1, false},
		{"20 Mbit/s", 560 * time.Microsecond, 1, false},
		{"150 Mbit/s", 75 * time.Microsecond, 1, true},
		{"already batched", 100 * time.Microsecond, 32, false},
	} {
		var c Reader
		now, paused := time.Unix(1, 0), 0
		for i := 0; i < 2000; i++ {
			now = now.Add(tc.gap)
			if c.observe(now, tc.packets) {
				paused++
			}
		}
		if got := paused > 1000; got != tc.want {
			t.Errorf("%s: paused %d of 2000 reads", tc.name, paused)
		}
	}
	// 密集流停止后，下一个零星的包不得再等待
	var c Reader
	now := time.Unix(1, 0)
	for i := 0; i < 2000; i++ {
		now = now.Add(50 * time.Microsecond)
		c.observe(now, 1)
	}
	if c.observe(now.Add(time.Second), 1) {
		t.Error("lone packet after a pause was delayed")
	}
}
