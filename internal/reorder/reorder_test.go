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
		h := newHarness(20 * time.Millisecond)
		h.push(1000)
		h.push(1002)
		h.push(1000 + jump) // 旧会话仍活跃：直接投递，不影响窗口
		h.expect(t, 1000, 1000+jump)
		time.Sleep(60 * time.Millisecond)
		h.expect(t, 1002)
		h.push(1001+jump, 1003+jump) // 旧会话已沉寂：以新序号重新同步
		h.push(1002 + jump)
		h.expect(t, 1001+jump, 1002+jump, 1003+jump)
	}
	h := newHarness(5 * time.Millisecond)
	for _, base := range []uint32{5, 5 + 1<<25, 77} {
		time.Sleep(20 * time.Millisecond)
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

// 回归：万兆链路上一次外层重传期间会积压数万个包，窗口不得溢出作废；补齐后必须全部按序送达。
func TestLargeGapAtHighRate(t *testing.T) {
	const n = 100000
	h := newHarness(time.Hour)
	h.push(0)
	c := bufpool.Get(4)
	c.Retain(n)
	for i := uint32(2); i <= n; i++ {
		h.Push([]Item{{Seq: i, Data: c.Bytes()[:4], Ref: c}})
	}
	h.expect(t, 0)
	h.push(1)
	if len(h.got) != n || h.stats.Skipped.Load() != 0 {
		t.Fatalf("delivered %d of %d, skipped %d", len(h.got), n, h.stats.Skipped.Load())
	}
	h.got = h.got[:0]
	h.push(n-40000, 5) // 扩大后的去重窗口仍能识别很早之前投递过的序号
	h.expect(t)
}

func TestHeldBytesAreBounded(t *testing.T) {
	h := newHarness(time.Hour)
	h.push(0)
	c := bufpool.Get(64 << 10)
	for i := uint32(2); i < 2+2*uint32(maxHeld/(64<<10)); i++ {
		c.Retain(1)
		h.Push([]Item{{Seq: i, Data: c.Bytes()[:64<<10], Ref: c}})
	}
	if h.heldB > maxHeld || len(h.got) == 0 {
		t.Fatalf("held %d bytes, delivered %d", h.heldB, len(h.got))
	}
}

// 会话空闲过期后重建：新的随机序号可能恰好落在旧窗口内，不得被当成重复包丢弃。
func TestRestartInsideOldWindow(t *testing.T) {
	h := newHarness(time.Hour)
	for i := uint32(1000); i < 1100; i++ {
		h.push(i)
		h.PushExpress([]Item{item(i)})
	}
	h.got = h.got[:0]
	h.push(1050) // 旧会话仍活跃：确实是重复
	h.PushExpress([]Item{item(1050)})
	h.expect(t)
	h.alive -= 2 * staleAfter
	h.xalive -= 2 * staleAfter
	h.push(1050, 1051)
	h.PushExpress([]Item{item(1060), item(1061), item(1060)})
	h.expect(t, 1050, 1051, 1060, 1061)
}

// 回归：一条 lane 停滞后恢复，送来远远落后的数据。万兆下几十毫秒就是数万个包，
// 不得当成对端重启而让窗口跳回去，否则后续正常数据会被成批作废。
func TestVeryLateLaneDoesNotResetWindow(t *testing.T) {
	h := newHarness(10 * time.Millisecond)
	h.push(0)
	const n = 200000
	c := bufpool.Get(4)
	c.Retain(2 * n)
	batch := func(from, to uint32) {
		items := make([]Item, 0, to-from)
		for i := from; i < to; i++ {
			items = append(items, Item{Seq: i, Data: c.Bytes()[:4], Ref: c})
		}
		h.Push(items)
	}
	batch(2, 1000) // 1 丢失，超时后跳过
	time.Sleep(40 * time.Millisecond)
	batch(1000, n)
	h.got = h.got[:0]
	h.push(1, n, 1) // 落后 20 万个序号：补投一次，窗口保持不动，重复的丢弃
	h.expect(t, 1, n)
	if s := h.stats.Skipped.Load(); s != 1 {
		t.Fatalf("skipped %d, want 1", s)
	}
}

// 回归：写出跟不上时，提交方必须等待，待写出的数据量有上限。
func TestSlowConsumerAppliesBackpressure(t *testing.T) {
	var hold atomic.Int64
	var st Stats
	var delivered atomic.Int64
	release := make(chan struct{})
	b := New(func(p [][]byte) { <-release; delivered.Add(int64(len(p))) }, &hold, &st)
	c := bufpool.Get(64 << 10)
	const batch, total = 16, 1024
	var pushed atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for l := uint32(0); l < 2; l++ { // 两条 lane 交替提交
			wg.Add(1)
			go func() {
				defer wg.Done()
				for s := uint32(0); s < total/batch; s++ {
					if s%2 != l {
						continue
					}
					items := make([]Item, batch)
					c.Retain(batch)
					for i := range items {
						items[i] = Item{Seq: s*batch + uint32(i), Data: c.Bytes()[:64<<10], Ref: c}
					}
					b.PushExpress(items)
					pushed.Add(batch)
				}
			}()
		}
		wg.Wait()
	}()
	time.Sleep(100 * time.Millisecond)
	if n := pushed.Load() * 64 << 10; n > 3*maxOut {
		t.Fatalf("%d bytes accepted while the consumer is stuck", n)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("producers never resumed")
	}
	for i := 0; i < 100 && delivered.Load() != total; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if delivered.Load() != total {
		t.Fatalf("delivered %d of %d", delivered.Load(), total)
	}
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
	h.Buffer.mu.Lock() // 积压较多时由独立协程投递，关闭会丢弃尚未投递的数据
	for h.delivering {
		h.drained.Wait()
	}
	h.Buffer.mu.Unlock()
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
