// Package fec 把一批加密记录切成与 TCP 段对齐、自描述的分片，并附带 Reed-Solomon 冗余。
//
// 每个分片恰好占一个 TCP 段，且自带块号、序号和校验，因此接收端从链路上单独截获任何一个段
// 都能独立识别它；一个块只要收到任意 k 个分片即可还原，不必等待丢失段的重传。
//
//	分片 = [标记 u8][序号 u8][k u8][m u8][块号 u32][载荷长 u16][分片长 u16][CRC32C u32] [载荷]
//	数据区 = [首记录序号 u64][记录数 u16][总长 u32][记录...]，均分为 k 个分片，末片可短
package fec

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"math"
	"sync"

	"github.com/klauspost/reedsolomon"

	"t2d/internal/bufpool"
)

const (
	// Marker 是分片首字节；普通记录的首字节恒为 0，按序读取时据此区分两者。
	Marker = 0x53
	// HeaderSize 是分片头长度。
	HeaderSize = 16
	// MetaSize 是数据区前缀长度。
	MetaSize = 14
	// BlockData 是单块的目标数据分片数：越大冗余越省，但解码要等的数据也越多。
	BlockData = 32
	// MinSegment 是启用分片所需的最小 MSS。
	MinSegment = 512

	maxData   = 160
	maxParity = 48
	// maxAhead 限制旁路路径可以超前按序路径多少个块，约束内存占用。
	maxAhead = 2048
	maxOpen  = 512
)

var (
	castagnoli = crc32.MakeTable(crc32.Castagnoli)
	errShard   = errors.New("malformed shard")
	errBlock   = errors.New("malformed block")
)

type codecKey struct{ k, m int }

var codecs sync.Map // codecKey -> reedsolomon.Encoder

func codec(k, m int) (reedsolomon.Encoder, error) {
	if v, ok := codecs.Load(codecKey{k, m}); ok {
		return v.(reedsolomon.Encoder), nil
	}
	enc, err := reedsolomon.New(k, m, reedsolomon.WithMaxGoroutines(1), reedsolomon.WithInversionCache(false))
	if err != nil {
		return nil, err
	}
	codecs.Store(codecKey{k, m}, enc)
	return enc, nil
}

// Shard 是解析出的分片。
type Shard struct {
	Index, K, M int
	Block       uint32
	Size        int // 该块的标准分片长度
	Payload     []byte
	raw         []byte
}

// Parse 解析 b 开头的分片；数据不足时 ok=false 且 err=nil。
func Parse(b []byte) (s Shard, n int, ok bool, err error) {
	if len(b) < HeaderSize {
		return s, 0, false, nil
	}
	s.Index, s.K, s.M = int(b[1]), int(b[2]), int(b[3])
	s.Block = binary.BigEndian.Uint32(b[4:])
	l := int(binary.BigEndian.Uint16(b[8:]))
	s.Size = int(binary.BigEndian.Uint16(b[10:]))
	if b[0] != Marker || s.K == 0 || s.K > maxData || s.M > maxParity || s.Index >= s.K+s.M || l == 0 || l > s.Size ||
		(s.Index != s.K-1 && l != s.Size) {
		return s, 0, false, errShard
	}
	n = HeaderSize + l
	if len(b) < n {
		return s, 0, false, nil
	}
	s.raw = b[:n]
	s.Payload = b[HeaderSize:n:n]
	return s, n, true, nil
}

func checksum(raw []byte, key uint32) uint32 {
	return crc32.Update(crc32.Update(key, castagnoli, raw[:12]), castagnoli, raw[HeaderSize:])
}

// Verify 校验分片完整性。旁路读取绕过了 TCP 校验和，也可能从非分片边界开始，必须先校验。
func (s *Shard) Verify(key uint32) bool {
	return binary.BigEndian.Uint32(s.raw[12:]) == checksum(s.raw, key)
}

func putHeader(b []byte, idx, k, m int, block uint32, l, size int, key uint32) {
	b[0], b[1], b[2], b[3] = Marker, byte(idx), byte(k), byte(m)
	binary.BigEndian.PutUint32(b[4:], block)
	binary.BigEndian.PutUint16(b[8:], uint16(l))
	binary.BigEndian.PutUint16(b[10:], uint16(size))
	binary.BigEndian.PutUint32(b[12:], checksum(b[:HeaderSize+l], key))
}

// ---------------------------------------------------------------- 编码

// Encoder 为一条连接生成分片。不可并发使用。
type Encoder struct {
	key    uint32
	block  uint32
	buf    []byte
	pad    []byte
	shards [][]byte
	out    [][]byte
}

// NewEncoder 创建编码器；key 由连接密钥派生，两端一致。
func NewEncoder(key uint32) *Encoder { return &Encoder{key: key} }

// Capacity 返回给定 MSS 下单块的目标数据量。
func Capacity(mss int) int { return BlockData*(mss-HeaderSize) - MetaSize }

// Fits 报告 n 字节的数据能否放入一个块。
func Fits(n, mss int) bool { return n+MetaSize <= maxData*(mss-HeaderSize) }

// Encode 把若干条完整记录编码为一个块。返回的每个切片都必须从新的 TCP 段开始发送，
// 并在下次调用前有效。
func (e *Encoder) Encode(records []byte, firstSeq uint64, count, mss int, parity func(k int) int) ([][]byte, error) {
	size := mss - HeaderSize
	total := MetaSize + len(records)
	k := (total + size - 1) / size
	if k > maxData {
		return nil, errBlock
	}
	if k == 1 {
		size = total
	}
	m := min(parity(k), maxParity)
	stride := HeaderSize + size
	need := (k + m) * stride
	if cap(e.buf) < need {
		e.buf = make([]byte, need)
	}
	buf := e.buf[:need]

	var meta [MetaSize]byte
	binary.BigEndian.PutUint64(meta[0:], firstSeq)
	binary.BigEndian.PutUint16(meta[8:], uint16(count))
	binary.BigEndian.PutUint32(meta[10:], uint32(total))

	e.shards = e.shards[:0]
	src := records
	last := 0
	for i := 0; i < k; i++ {
		p := buf[i*stride+HeaderSize : (i+1)*stride]
		n := 0
		if i == 0 {
			n = copy(p, meta[:])
		}
		c := copy(p[n:], src)
		src = src[c:]
		n += c
		last = n
		e.shards = append(e.shards, p)
	}
	if last < size { // 末片按零填充参与编码，但不发送填充部分
		if cap(e.pad) < size {
			e.pad = make([]byte, size)
		}
		pad := e.pad[:size]
		clear(pad[copy(pad, e.shards[k-1][:last]):])
		e.shards[k-1] = pad
	}
	pbase := (k-1)*stride + HeaderSize + last // 冗余分片紧跟在末片之后
	for i := 0; i < m; i++ {
		e.shards = append(e.shards, buf[pbase+i*stride+HeaderSize:pbase+(i+1)*stride])
	}
	switch {
	case m == 0:
	case k == 1:
		for i := 0; i < m; i++ {
			copy(e.shards[1+i], e.shards[0])
		}
	default:
		enc, err := codec(k, m)
		if err != nil {
			return nil, err
		}
		if err := enc.Encode(e.shards); err != nil {
			return nil, err
		}
	}
	for i := 0; i < k; i++ {
		l := size
		if i == k-1 {
			l = last
		}
		putHeader(buf[i*stride:], i, k, m, e.block, l, size, e.key)
	}
	for i := 0; i < m; i++ {
		putHeader(buf[pbase+i*stride:], k+i, k, m, e.block, size, size, e.key)
	}
	e.block++

	e.out = append(e.out[:0], buf[:pbase])
	if m > 0 {
		if size == mss-HeaderSize {
			e.out = append(e.out, buf[pbase:pbase+m*stride])
		} else { // 小分片必须各占一个段，否则会随同一个段一起丢失
			for i := 0; i < m; i++ {
				e.out = append(e.out, buf[pbase+i*stride:pbase+(i+1)*stride])
			}
		}
	}
	return e.out, nil
}

// ---------------------------------------------------------------- 解码

type block struct {
	k, m, size int
	have       int
	dataHave   int
	got        [(maxData + maxParity + 63) / 64]uint64
	lens       int // 末片长度，0 表示未知
	mem        *bufpool.Chunk
	done       bool
	distrust   bool // 旁路数据解密失败，只接受按序路径
	firstSeq   uint64
	count      int
}

// Decoded 是还原出的块。用完后需要 Release。
type Decoded struct {
	Block    uint32
	FirstSeq uint64
	Count    int
	Records  []byte
	mem      *bufpool.Chunk
}

// Release 归还内存。
func (d *Decoded) Release() { d.mem.Release() }

// Decoder 接收来自旁路与按序两条路径的分片，保证每个块只还原一次。可并发使用。
type Decoder struct {
	mu     sync.Mutex
	key    uint32
	next   uint32 // 按序路径尚未走完的第一个块
	blocks map[uint32]*block
	closed bool
	ahead  uint32 // 旁路见过的最大块号 + 1

	seen   uint32 // 旁路识别出的有效分片数
	passed uint32 // 按序路径走过的块数
	late   uint32 // 其中必须等待重传才得以还原的块数
}

// NewDecoder 创建解码器。
func NewDecoder(key uint32) *Decoder { return &Decoder{key: key, blocks: map[uint32]*block{}} }

// Counters 返回累计计数，供发送端评估冗余是否充足。
func (d *Decoder) Counters() (seen, passed, late uint32) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.seen, d.passed, d.late
}

// Early 处理旁路截获的一个分片（调用方需已通过 Verify）。块可还原时返回结果。
func (d *Decoder) Early(s *Shard) *Decoded {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.seen++
	ahead := int32(s.Block - d.next)
	if ahead < 0 || ahead > maxAhead {
		return nil
	}
	if int32(s.Block+1-d.ahead) > 0 {
		d.ahead = s.Block + 1
	}
	if b := d.blocks[s.Block]; b != nil && b.distrust {
		return nil
	}
	if d.blocks[s.Block] == nil && len(d.blocks) >= maxOpen {
		return nil
	}
	dec, _ := d.insert(s)
	return dec
}

// InOrder 处理按序路径上的一个分片。seq 在块结束时返回下一条记录的序号。
func (d *Decoder) InOrder(s *Shard) (dec *Decoded, nextSeq uint64, end bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s.Block != d.next {
		return nil, 0, false, errBlock
	}
	b := d.blocks[s.Block]
	if b == nil || !b.done {
		if dec, err = d.insert(s); err != nil {
			return nil, 0, false, err
		}
		b = d.blocks[s.Block]
		if dec != nil && int32(d.ahead-s.Block) > 1 {
			d.late++ // 旁路早已看到后面的块，说明这个块是在等重传
		}
	}
	if s.Index < s.K+s.M-1 {
		return dec, 0, false, nil
	}
	if !b.done {
		return nil, 0, false, errBlock
	}
	delete(d.blocks, s.Block)
	d.next++
	d.passed++
	return dec, b.firstSeq + uint64(b.count), true, nil
}

// Distrust 撤销一个由旁路还原但认证失败的块，改由按序路径重新提供。
func (d *Decoder) Distrust(id uint32) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if b := d.blocks[id]; b != nil {
		*b = block{k: b.k, m: b.m, size: b.size, distrust: true}
	}
}

// Close 释放未完成的块。
func (d *Decoder) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	for id, b := range d.blocks {
		if b.mem != nil {
			b.mem.Release()
		}
		delete(d.blocks, id)
	}
}

func (d *Decoder) insert(s *Shard) (*Decoded, error) {
	b := d.blocks[s.Block]
	if b == nil {
		b = &block{k: s.K, m: s.M, size: s.Size}
		d.blocks[s.Block] = b
	}
	if b.done {
		return nil, nil
	}
	if b.k != s.K || b.m != s.M || b.size != s.Size {
		if !b.distrust && b.have > 0 {
			// 先前由旁路写入的几何参数与按序数据矛盾：以按序数据为准。
			if b.mem != nil {
				b.mem.Release()
			}
			*b = block{k: s.K, m: s.M, size: s.Size, distrust: true}
		} else {
			b.k, b.m, b.size = s.K, s.M, s.Size
		}
	}
	w, bit := s.Index/64, uint64(1)<<(s.Index%64)
	if b.got[w]&bit != 0 {
		return nil, nil
	}
	if b.mem == nil {
		b.mem = bufpool.Get((b.k + b.m) * b.size)
	}
	copy(b.mem.Bytes()[s.Index*b.size:], s.Payload)
	b.got[w] |= bit
	b.have++
	if s.Index < b.k {
		b.dataHave++
		if s.Index == b.k-1 {
			b.lens = len(s.Payload)
			clear(b.mem.Bytes()[s.Index*b.size+b.lens : b.k*b.size])
		}
	}
	if b.have < b.k {
		return nil, nil
	}
	if b.dataHave < b.k {
		if err := b.reconstruct(); err != nil {
			return nil, err
		}
	}
	return b.finish(s.Block)
}

func (b *block) reconstruct() error {
	mem := b.mem.Bytes()
	if b.k == 1 { // 冗余即副本
		for i := 1; i <= b.m; i++ {
			if b.got[i/64]&(1<<(i%64)) != 0 {
				copy(mem[:b.size], mem[i*b.size:(i+1)*b.size])
				return nil
			}
		}
		return errBlock
	}
	enc, err := codec(b.k, b.m)
	if err != nil {
		return err
	}
	shards := make([][]byte, b.k+b.m)
	for i := range shards {
		p := mem[i*b.size : (i+1)*b.size]
		if b.got[i/64]&(1<<(i%64)) == 0 {
			p = p[:0:b.size] // 长度为 0、容量足够：库会原地写入
		}
		shards[i] = p
	}
	return enc.ReconstructData(shards)
}

func (b *block) finish(id uint32) (*Decoded, error) {
	mem := b.mem.Bytes()
	total := int(binary.BigEndian.Uint32(mem[10:]))
	if total < MetaSize || total > b.k*b.size {
		b.mem.Release()
		*b = block{k: b.k, m: b.m, size: b.size, distrust: true}
		return nil, errBlock
	}
	b.firstSeq = binary.BigEndian.Uint64(mem)
	b.count = int(binary.BigEndian.Uint16(mem[8:]))
	b.done = true
	dec := &Decoded{Block: id, FirstSeq: b.firstSeq, Count: b.count, Records: mem[MetaSize:total], mem: b.mem}
	b.mem = nil
	return dec, nil
}

// ---------------------------------------------------------------- 冗余度

// failTarget 是单块无法还原的目标概率。失败只意味着这一块退回等待重传，因此无需追求极小；
// 实际丢包若比独立随机更集中（突发），由接收端反馈追加冗余来补偿。
const failTarget = 1e-3

// Parity 返回丢段率为 loss 时，k 个数据分片所需的冗余分片数。
func Parity(k int, loss float64) int {
	if loss <= 0 {
		return 0
	}
	loss = min(loss, 0.5)
	for m := 1; m < maxParity; m++ {
		if tail(k+m, m, loss) < failTarget {
			return m
		}
	}
	return maxParity
}

// tail 返回 n 个分片中丢失超过 m 个的概率（二项分布）。
func tail(n, m int, p float64) float64 {
	term := math.Pow(1-p, float64(n))
	sum := term
	for i := 1; i <= m; i++ {
		term *= float64(n-i+1) / float64(i) * p / (1 - p)
		sum += term
	}
	return 1 - sum
}
