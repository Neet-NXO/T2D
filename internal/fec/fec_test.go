package fec

import (
	"bytes"
	"math/rand/v2"
	"testing"
)

const key = 0xdeadbeef

func randomBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rand.Uint32())
	}
	return b
}

// shardsOf 把编码输出还原成独立的分片（等价于逐个 TCP 段）。
func shardsOf(t testing.TB, parts [][]byte) (out []Shard) {
	for _, p := range parts {
		p = append([]byte(nil), p...)
		for len(p) > 0 {
			s, n, ok, err := Parse(p)
			if err != nil || !ok {
				t.Fatalf("parse: ok=%v err=%v", ok, err)
			}
			if !s.Verify(key) {
				t.Fatal("checksum mismatch")
			}
			out = append(out, s)
			p = p[n:]
		}
	}
	return
}

func TestRecoverFromAnyKShards(t *testing.T) {
	const mss = 1448
	for _, size := range []int{1, 100, 1417, 1418, 1419, 5000, 45000, 120000} {
		for _, m := range []int{1, 2, 5} {
			enc, dec := NewEncoder(key), NewDecoder(key)
			for round := uint32(0); round < 20; round++ {
				data := randomBytes(size)
				parts, err := enc.Encode(data, 7+uint64(round), 3, mss, func(int) int { return m })
				if err != nil {
					t.Fatal(err)
				}
				for _, p := range parts {
					if len(p)%mss != 0 && len(p) > mss && p[1] != 0 {
						t.Fatalf("parity part not aligned to segments: %d", len(p))
					}
				}
				shards := shardsOf(t, parts)
				k := shards[0].K
				// 随机丢掉 m 个，其余乱序到达
				order := rand.Perm(k + m)[m:]
				var got *Decoded
				for i, idx := range order {
					d := dec.Early(&shards[idx])
					if d != nil {
						if got != nil || i != k-1 {
							t.Fatalf("size=%d m=%d decoded at shard %d of %d", size, m, i, k)
						}
						got = d
					}
				}
				if got == nil || !bytes.Equal(got.Records, data) || got.FirstSeq != 7+uint64(round) || got.Count != 3 {
					t.Fatalf("size=%d m=%d round=%d not recovered", size, m, round)
				}
				got.Release()
				// 按序路径随后走过同一个块：不得重复投递，并给出正确的后续序号
				for i := range shards {
					d, next, end, err := dec.InOrder(&shards[i])
					if err != nil || d != nil {
						t.Fatalf("in-order replay: dec=%v err=%v", d, err)
					}
					if end != (i == len(shards)-1) || (end && next != 10+uint64(round)) {
						t.Fatalf("end=%v next=%d at %d", end, next, i)
					}
				}
			}
		}
	}
}

func TestInOrderAloneAndLateAccounting(t *testing.T) {
	enc, dec := NewEncoder(key), NewDecoder(key)
	var all [][]Shard
	for i := 0; i < 3; i++ {
		parts, _ := enc.Encode(randomBytes(6000), uint64(i), 1, 1448, func(int) int { return 1 })
		all = append(all, shardsOf(t, parts))
	}
	// 块 0 缺两个分片（超过冗余），旁路看到了块 1
	dec.Early(&all[0][0])
	for i := range all[1] {
		if d := dec.Early(&all[1][i]); d != nil {
			d.Release()
		}
	}
	decoded := 0
	for _, shards := range all {
		for i := range shards {
			d, _, _, err := dec.InOrder(&shards[i])
			if err != nil {
				t.Fatal(err)
			}
			if d != nil {
				decoded++
				d.Release()
			}
		}
	}
	if decoded != 2 {
		t.Fatalf("in-order path decoded %d blocks, want 2", decoded)
	}
	if _, passed, late := dec.Counters(); passed != 3 || late != 1 {
		t.Fatalf("passed=%d late=%d", passed, late)
	}
	// 已经走过的块被重放时应忽略
	if d := dec.Early(&all[0][0]); d != nil || len(dec.blocks) != 0 {
		t.Fatal("stale shard accepted")
	}
}

func TestForgedEarlyShardCannotBlockInOrderPath(t *testing.T) {
	enc, dec := NewEncoder(key), NewDecoder(key)
	data := randomBytes(4000)
	parts, _ := enc.Encode(data, 0, 1, 1448, func(int) int { return 1 })
	shards := shardsOf(t, parts)
	forged := shards[0]
	forged.K, forged.M, forged.Size = 9, 2, 700
	forged.Payload = make([]byte, 700)
	dec.Early(&forged)
	bad := shards[1]
	bad.Payload = randomBytes(len(bad.Payload))
	for i := range shards {
		d, _, _, err := dec.InOrder(&shards[i])
		if err != nil {
			t.Fatal(err)
		}
		if d != nil && !bytes.Equal(d.Records, data) {
			t.Fatal("corrupted data")
		}
	}
	// 旁路还原出错误数据后被撤销，按序路径仍能给出正确结果
	parts, _ = enc.Encode(data, 1, 1, 1448, func(int) int { return 1 })
	shards = shardsOf(t, parts)
	bad = shards[1]
	bad.Payload = randomBytes(len(bad.Payload))
	dec.Early(&shards[0])
	dec.Early(&bad)
	if d := dec.Early(&shards[2]); d == nil {
		t.Fatal("expected early decode")
	} else {
		dec.Distrust(d.Block)
		d.Release()
	}
	ok := false
	for i := range shards {
		d, _, _, err := dec.InOrder(&shards[i])
		if err != nil {
			t.Fatal(err)
		}
		ok = ok || d != nil && bytes.Equal(d.Records, data)
	}
	if !ok {
		t.Fatal("in-order path did not recover the distrusted block")
	}
}

func TestVerifyRejectsCorruption(t *testing.T) {
	enc := NewEncoder(key)
	parts, _ := enc.Encode(randomBytes(100), 0, 1, 1448, func(int) int { return 0 })
	raw := append([]byte(nil), parts[0]...)
	for i := range raw {
		raw[i] ^= 1
		if s, _, ok, _ := Parse(raw); ok && s.Verify(key) {
			t.Fatalf("flip at %d not detected", i)
		}
		raw[i] ^= 1
	}
	if s, _, _, _ := Parse(raw); s.Verify(key + 1) {
		t.Fatal("wrong key accepted")
	}
}

func TestParityMonotonic(t *testing.T) {
	for _, p := range []float64{0.001, 0.01, 0.03, 0.05, 0.1, 0.2} {
		prev := 0
		for _, k := range []int{1, 2, 8, 16, 32} {
			m := Parity(k, p)
			if m < prev {
				t.Fatalf("parity not monotonic at k=%d p=%v", k, p)
			}
			prev = m
			t.Logf("loss=%.1f%% k=%d m=%d overhead=%.0f%%", p*100, k, m, 100*float64(m)/float64(k))
		}
	}
	if Parity(32, 0) != 0 {
		t.Fatal("no loss must not add parity")
	}
}

func BenchmarkEncode32x4(b *testing.B) {
	enc := NewEncoder(key)
	data := randomBytes(Capacity(1448))
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := enc.Encode(data, 0, 1, 1448, func(int) int { return 4 }); err != nil {
			b.Fatal(err)
		}
	}
}
