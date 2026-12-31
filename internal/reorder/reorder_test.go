package reorder

import (
	"encoding/binary"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"t2d/internal/bufpool"
)

type harness struct {
	*Buffer
	mu    sync.Mutex
	got   []uint32
	hold  atomic.Int64
	stats Stats
}

func newHarness(hold time.Duration) *harness {
	h := &harness{}
	h.hold.Store(int64(hold))
	h.Buffer = New(func(pkts [][]byte) {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, p := range pkts {
			h.got = append(h.got, binary.BigEndian.Uint32(p))
		}
	}, &h.hold, &h.stats)
	return h
}

func item(seq uint32) Item {
	c := bufpool.Get(4)
	binary.BigEndian.PutUint32(c.Bytes(), seq)
	return Item{Seq: seq, Data: c.Bytes()[:4], Ref: c}
}

func (h *harness) push(seqs ...uint32) {
	items := make([]Item, len(seqs))
	for i, s := range seqs {
		items[i] = item(s)
	}
	h.Push(items)
}

func (h *harness) expect(t *testing.T, want ...uint32) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.got) != len(want) {
		t.Fatalf("got %v want %v", h.got, want)
	}
	for i := range want {
		if h.got[i] != want[i] {
			t.Fatalf("got %v want %v", h.got, want)
		}
	}
	h.got = h.got[:0]
}

func TestRestoresOrderAcrossWraparound(t *testing.T) {
	h := newHarness(time.Hour)
	s := ^uint32(2) // 随后跨越 2^32
	h.push(s)
	h.push(s+2, s+3)
	h.expect(t, s)
	h.push(s + 1)
	h.expect(t, s+1, s+2, s+3)
	h.push(s+5, s+4, s+6)
	h.expect(t, s+4, s+5, s+6)
	h.push(s+2, s+6) // 重复
	h.expect(t)
	if n := h.stats.Duplicates.Load(); n != 2 {
		t.Fatalf("duplicates=%d", n)
	}
}

func TestSkipsGapAfterHoldAndDeliversLate(t *testing.T) {
	h := newHarness(20 * time.Millisecond)
	h.push(10)
	h.push(12, 13)
	h.push(15)
	h.expect(t, 10)
	time.Sleep(80 * time.Millisecond)
	h.expect(t, 12, 13, 15)
	h.push(11, 11, 14)
	h.expect(t, 11, 14)
	if s, l, d := h.stats.Skipped.Load(), h.stats.Late.Load(), h.stats.Duplicates.Load(); s != 2 || l != 2 || d != 1 {
		t.Fatalf("skipped=%d late=%d dup=%d", s, l, d)
	}
}

func TestResyncAfterPeerRestart(t *testing.T) {
	for _, jump := range []uint32{1 << 20, ^uint32(0) - 1<<20} { // 远超前、远落后
		h := newHarness(time.Hour)
		h.push(1000)
		h.push(1002)
		h.push(1000+jump, 1001+jump)
		h.expect(t, 1000, 1002, 1000+jump, 1001+jump)
	}
	h := newHarness(time.Hour)
	for _, base := range []uint32{5, 5 + 1<<25, 77} {
		h.PushExpress([]Item{item(base), item(base + 2), item(base + 1), item(base + 2), item(base)})
		h.expect(t, base, base+2, base+1)
	}
}

func TestWindowGrowth(t *testing.T) {
	h := newHarness(time.Hour)
	h.push(0)
	var want []uint32
	for i := uint32(5000); i >= 2; i-- {
		h.push(i)
	}
	h.expect(t, 0)
	h.push(1)
	for i := uint32(1); i <= 5000; i++ {
		want = append(want, i)
	}
	h.expect(t, want...)
}

// 多条 lane 并发提交：不丢、不重、严格有序。
func TestConcurrentLanes(t *testing.T) {
	const total, lanes = 40000, 6
	h := newHarness(time.Hour)
	h.push(0)
	var ch [lanes]chan []Item
	var wg sync.WaitGroup
	for i := range ch {
		ch[i] = make(chan []Item, 64)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range ch[i] {
				h.Push(it)
			}
		}()
	}
	for seq := uint32(1); seq < total; {
		n := min(1+rand.Uint32N(20), total-seq)
		var a, b []Item
		for j := uint32(0); j < n; j++ {
			a = append(a, item(seq+j))
			b = append(b, item(seq+j))
		}
		l := rand.IntN(lanes)
		ch[l] <- a
		if n%5 == 0 { // 冗余副本走另一条 lane
			ch[(l+1)%lanes] <- b
		}
		seq += n
	}
	for i := range ch {
		close(ch[i])
	}
	wg.Wait()
	h.Close()
	h.push(total) // 关闭后安全忽略
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.got) != total {
		t.Fatalf("delivered %d of %d", len(h.got), total)
	}
	for i, s := range h.got {
		if s != uint32(i) {
			t.Fatalf("position %d has seq %d", i, s)
		}
	}
}

func BenchmarkPushInOrder(b *testing.B) {
	var hold atomic.Int64
	var st Stats
	buf := New(func([][]byte) {}, &hold, &st)
	c := bufpool.Get(4)
	items := make([]Item, 32)
	b.ReportAllocs()
	for i := 0; i < b.N; i += len(items) {
		c.Retain(len(items))
		for j := range items {
			items[j] = Item{Seq: uint32(i + j), Data: c.Bytes()[:4], Ref: c}
		}
		buf.Push(items)
	}
}
