//go:build !linux

package cpuload

import "time"

func read(time.Time) (sample, bool) { return sample{}, false }

func selfTime() (time.Duration, bool) { return 0, false }
