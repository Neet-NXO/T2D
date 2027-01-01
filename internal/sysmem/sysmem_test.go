package sysmem

import "testing"

func TestScale(t *testing.T) {
	for _, c := range []struct {
		total uint64
		want  int
	}{{256 << 20, 4 << 20}, {2 << 30, 16 << 20}, {4 << 30, 32 << 20}, {64 << 30, 64 << 20}} {
		if got := scale(c.total, 128, 4<<20, 64<<20); got != c.want {
			t.Errorf("total=%d got=%d want=%d", c.total, got, c.want)
		}
	}
	if Total() == 0 {
		t.Error("total memory unknown")
	}
}
