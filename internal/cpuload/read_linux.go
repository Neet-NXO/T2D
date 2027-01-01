//go:build linux

package cpuload

import (
	"bytes"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// selfTime 返回本进程累计占用的 CPU 时间。
func selfTime() (time.Duration, bool) {
	var ru unix.Rusage
	if unix.Getrusage(unix.RUSAGE_SELF, &ru) != nil {
		return 0, false
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano()), true
}

func read(now time.Time) (s sample, ok bool) {
	s.at = now
	if s.self, ok = selfTime(); !ok {
		return s, false
	}
	f, err := os.Open("/proc/stat")
	if err != nil {
		return s, false
	}
	defer f.Close()
	var buf [256]byte
	n, _ := f.Read(buf[:])
	line, _, _ := bytes.Cut(buf[:n], []byte("\n"))
	fields := bytes.Fields(line) // cpu user nice system idle iowait irq softirq steal guest guest_nice
	if len(fields) < 9 || string(fields[0]) != "cpu" {
		return s, false
	}
	for i, f := range fields[1:9] {
		v, err := strconv.ParseFloat(string(f), 64)
		if err != nil {
			return s, false
		}
		s.total += v
		if i == 3 || i == 4 {
			s.idle += v
		}
	}
	return s, true
}
