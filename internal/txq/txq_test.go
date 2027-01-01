package txq

import (
	"bytes"
	"testing"
	"time"

	"t2d/internal/wire"
)

func add(q *Queue, f *Flow, pkts ...[]byte) {
	b := q.NewBatch()
	for _, p := range pkts {
		b.Add(f, p, nil)
	}
	b.Commit()
}

func wg(kind byte, size int) []byte {
	p := make([]byte, size)
	p[0] = kind
	return p
}

func TestReorderableOnlyForSmallWireGuard(t *testing.T) {
	cases := []struct {
		p    []byte
		want bool
	}{
		{wg(4, 96), true}, {wg(1, 148), true}, {wg(4, 256), true}, {wg(4, 1452), false}, {wg(4, 16), false},
		{bytes.Repeat([]byte{4}, 96), false}, {wg(5, 96), false}, {wg(0, 96), false}, {nil, false},
	}
	for i, c := range cases {
		if got := Reorderable(c.p); got != c.want {
			t.Errorf("case %d: got %v", i, got)
		}
	}
}

func TestSequencesAndExpressPriority(t *testing.T) {
	q := New(0)
	s := q.Attach()
	f := NewFlow(9)
	seq, xseq := f.seq, f.xseq
	add(q, f, wg(4, 1000), wg(4, 1000), wg(4, 100))
	pkts, ok := q.Pull(s, nil, 64<<10, time.Second, 0)
	if !ok || len(pkts) != 3 {
		t.Fatalf("ok=%v n=%d", ok, len(pkts))
	}
	if p := pkts[0]; p.Kind != wire.KindExpress || p.Seq != xseq+1 || p.Session != 9 || len(p.Data) != 100 {
		t.Fatalf("first packet %+v", p)
	}
	for i, p := range pkts[1:] {
		if p.Kind != wire.KindData || p.Seq != seq+1+uint32(i) {
			t.Fatalf("bulk packet %d: kind=%d seq=%d", i, p.Kind, p.Seq)
		}
	}
	Release(pkts)
	if q.Backlog() != 0 {
		t.Fatalf("backlog=%d", q.Backlog())
	}
}

func TestFairnessBetweenSessions(t *testing.T) {
	q := New(64 << 20)
	s := q.Attach()
	heavy, light := NewFlow(1), NewFlow(2)
	big := make([]byte, 1400)
	for i := 0; i < 2000; i++ {
		add(q, heavy, big)
	}
	add(q, light, big, big, big)
	pkts, _ := q.Pull(s, nil, 48<<10, time.Second, 0)
	n := 0
	for _, p := range pkts {
		if p.Session == 2 {
			n++
		}
	}
	Release(pkts)
	if n != 3 {
		t.Fatalf("light session got %d packets in the first 48KB, want 3", n)
	}
}

// 队列有界，且被丢弃的包不占用序号。
func TestBoundedAndDropsLeaveNoSequenceGaps(t *testing.T) {
	q := New(minBacklogCap)
	s := q.Attach()
	f := NewFlow(1)
	for i := 0; i < 5000; i++ {
		add(q, f, make([]byte, 1400))
	}
	if b := q.Backlog(); b > minBacklogCap {
		t.Fatalf("backlog %d exceeds cap", b)
	}
	if q.Stats.Dropped.Load() == 0 {
		t.Fatal("expected drops")
	}
	want := f.seq
	for q.Backlog() > 0 {
		pkts, _ := q.Pull(s, nil, 32<<10, time.Second, 0)
		for _, p := range pkts {
			if want++; p.Seq != want {
				t.Fatalf("seq %d want %d", p.Seq, want)
			}
		}
		Release(pkts)
	}
}

func TestStalePacketsAreDropped(t *testing.T) {
	q := New(0)
	q.SetPath(time.Millisecond, false)
	s := q.Attach()
	f := NewFlow(1)
	add(q, f, make([]byte, 1400), make([]byte, 1400))
	time.Sleep(250 * time.Millisecond)
	add(q, f, make([]byte, 700))
	pkts, _ := q.Pull(s, nil, 32<<10, time.Second, 0)
	if len(pkts) != 1 || len(pkts[0].Data) != 700 {
		t.Fatalf("got %d packets", len(pkts))
	}
	Release(pkts)
}

func TestDuplicatesGoToAnotherLane(t *testing.T) {
	q := New(0)
	a, b := q.Attach(), q.Attach()
	f := NewFlow(1)
	q.SetPath(50*time.Millisecond, true)
	add(q, f, wg(4, 100))
	first, _ := q.Pull(a, nil, 16<<10, time.Second, 0)
	second, _ := q.Pull(b, nil, 16<<10, time.Second, 0)
	if len(first) != 1 || len(second) != 1 || first[0].Seq != second[0].Seq || !bytes.Equal(first[0].Data, second[0].Data) {
		t.Fatalf("first=%d second=%d", len(first), len(second))
	}
	Release(first)
	Release(second)
	// 无损链路不产生冗余
	q.SetPath(50*time.Millisecond, false)
	add(q, f, wg(4, 100))
	pkts, _ := q.Pull(a, nil, 16<<10, time.Second, 0)
	Release(pkts)
	if pkts, _ = q.Pull(b, nil, 16<<10, 10*time.Millisecond, 0); len(pkts) != 0 {
		t.Fatal("unexpected duplicate on a clean path")
	}
}

func TestPullBlocksWakesAndCloses(t *testing.T) {
	q := New(0)
	f := NewFlow(1)
	s := q.Attach()
	type res struct {
		n  int
		ok bool
	}
	ch := make(chan res)
	pull := func(s *Slot, idle time.Duration) {
		p, ok := q.Pull(s, nil, 1<<20, idle, 0)
		n := len(p)
		Release(p)
		ch <- res{n, ok}
	}
	go pull(s, time.Minute)
	time.Sleep(10 * time.Millisecond)
	add(q, f, []byte("hello"))
	if r := <-ch; r.n != 1 || !r.ok {
		t.Fatalf("wake: %+v", r)
	}
	go pull(s, 10*time.Millisecond)
	if r := <-ch; r.n != 0 || !r.ok {
		t.Fatalf("idle timeout: %+v", r)
	}
	go pull(s, time.Minute)
	time.Sleep(10 * time.Millisecond)
	q.Detach(s)
	if r := <-ch; r.ok {
		t.Fatalf("detach: %+v", r)
	}
	// 一条 lane 离开后，数据仍能被其它 lane 取走
	s2 := q.Attach()
	add(q, f, []byte("again"))
	go pull(s2, time.Minute)
	if r := <-ch; r.n != 1 {
		t.Fatalf("other lane: %+v", r)
	}
	go pull(s2, time.Minute)
	time.Sleep(10 * time.Millisecond)
	q.Close()
	if r := <-ch; r.ok {
		t.Fatalf("close: %+v", r)
	}
	add(q, f, []byte("ignored"))
}

func TestGatherCollectsBatch(t *testing.T) {
	q := New(0)
	q.rate = 10 << 20
	s := q.Attach()
	f := NewFlow(1)
	add(q, f, make([]byte, 1400))
	go func() {
		for i := 0; i < 20; i++ {
			add(q, f, make([]byte, 1400))
		}
	}()
	pkts, _ := q.Pull(s, nil, 14000, time.Second, time.Second)
	if len(pkts) != 10 {
		t.Fatalf("gathered %d packets, want a full batch of 10", len(pkts))
	}
	Release(pkts)
}

func TestCodelReactsToStandingQueue(t *testing.T) {
	const ms = int64(time.Millisecond)
	var c codel
	drops := 0
	for now := int64(0); now < 2000*ms; now += ms {
		if c.drop(now, 50*ms, 20*ms, 100*ms, 1<<20) {
			drops++
		}
	}
	if drops < 10 || drops > 200 {
		t.Fatalf("drops=%d", drops)
	}
	var idle codel
	for now := int64(0); now < 2000*ms; now += ms {
		if idle.drop(now, 5*ms, 20*ms, 100*ms, 1<<20) {
			t.Fatal("dropped below target")
		}
	}
}

func BenchmarkAddPull(b *testing.B) {
	q := New(64 << 20)
	s := q.Attach()
	f := NewFlow(1)
	batch := q.NewBatch()
	p := make([]byte, 1420)
	var out []Packet
	b.SetBytes(int64(len(p)))
	b.ReportAllocs()
	for i := 0; i < b.N; i += 32 {
		for j := 0; j < 32; j++ {
			batch.Add(f, p, nil)
		}
		batch.Commit()
		out, _ = q.Pull(s, out[:0], 1<<20, time.Second, 0)
		Release(out)
	}
}

// 小包与积压的大块数据并存时，留出一条 lane 专供小包；并存状态结束后它恢复承载大块数据。
func TestReservedLaneForExpress(t *testing.T) {
	q := New(0)
	f := NewFlow(1)
	slots := make([]*Slot, reserveLanes)
	for i := range slots {
		slots[i] = q.Attach()
	}
	last := slots[len(slots)-1]
	bulk := func(n int) {
		for i := 0; i < n; i++ {
			add(q, f, wg(4, 1400))
		}
	}
	bulk(50)
	add(q, f, wg(4, 100))
	if last.Reserved() {
		t.Fatal("reserved before any backlog was observed")
	}
	p, _ := q.Pull(slots[0], nil, 3000, time.Second, 0) // 取走后仍有积压
	Release(p)
	add(q, f, wg(4, 100))
	if !last.Reserved() {
		t.Fatal("no lane reserved with express and bulk traffic mixed")
	}
	p, ok := q.Pull(last, nil, 64<<10, time.Second, 0)
	if !ok || len(p) != 1 || p[0].Kind != wire.KindExpress {
		t.Fatalf("reserved lane pulled %d packets, want the express one only", len(p))
	}
	Release(p)
	// 只剩大块数据：专用 lane 不取，且到时仍会返回以发送保活
	start := time.Now()
	p, ok = q.Pull(last, nil, 64<<10, 30*time.Millisecond, 0)
	if !ok || len(p) != 0 || time.Since(start) < 25*time.Millisecond {
		t.Fatalf("ok=%v n=%d after %v", ok, len(p), time.Since(start))
	}
	// 小包到来时优先唤醒专用 lane，且不影响其它 lane 取大块数据
	got := make(chan []Packet, 1)
	go func() {
		p, _ := q.Pull(last, nil, 64<<10, 5*time.Second, 0)
		got <- p
	}()
	for idle := false; !idle; time.Sleep(time.Millisecond) {
		q.mu.Lock()
		idle = last.idle
		q.mu.Unlock()
	}
	add(q, f, wg(4, 1400), wg(4, 120))
	select {
	case p := <-got:
		if len(p) != 1 || len(p[0].Data) != 120 {
			t.Fatalf("reserved lane got %d packets", len(p))
		}
		Release(p)
	case <-time.After(time.Second):
		t.Fatal("reserved lane was not woken for an express packet")
	}
	// 小包停止一段时间后恢复
	q.mu.Lock()
	q.xAt -= 2 * reserveFor
	q.mu.Unlock()
	bulk(1)
	if last.Reserved() {
		t.Fatal("lane still reserved without express traffic")
	}
	if p, _ = q.Pull(last, nil, 3000, time.Second, 0); len(p) == 0 || p[0].Kind != wire.KindData {
		t.Fatal("released lane must carry bulk data again")
	}
	Release(p)
	// 专用 lane 断开后不得再被引用
	q.mu.Lock()
	q.xAt, q.fullAt = q.now(), q.now()
	q.mu.Unlock()
	bulk(1)
	if !last.Reserved() {
		t.Fatal("not reserved again")
	}
	q.Detach(last)
	bulk(1)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.special != nil || len(q.slots) != reserveLanes-1 {
		t.Fatalf("special=%v slots=%d after detach", q.special, len(q.slots))
	}
}
