//go:build linux

package sysmem

import (
	"bytes"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

func total() uint64 {
	var si unix.Sysinfo_t
	if unix.Sysinfo(&si) != nil {
		return 0
	}
	t := uint64(si.Totalram) * uint64(si.Unit)
	// 容器内存限制（cgroup v2 / v1）可能远小于整机内存
	for _, f := range []string{"/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"} {
		if b, err := os.ReadFile(f); err == nil {
			if v, err := strconv.ParseUint(string(bytes.TrimSpace(b)), 10, 64); err == nil && v > 0 {
				t = min(t, v)
			}
		}
	}
	return t
}
