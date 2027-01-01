//go:build linux

package cpuload

import (
	"bytes"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

func read(now time.Time) (s sample, ok bool) {
	s.at = now
	var ru unix.Rusage
	if unix.Getrusage(unix.RUSAGE_SELF, &ru) != nil {
		return s, false
	}
	s.self = time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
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
