//go:build linux

package main

import (
	"encoding/binary"
	"log"
	"math/rand/v2"
	"time"

	"golang.org/x/sys/unix"
)

const (
	vnetHdr = 10
	maxGSO  = vnetHdr + 65536

	gsoNone  = 0
	gsoTCPv4 = 1
	gsoUDPL4 = 5
	ethExtra = 38 // 以太网帧头、FCS、前导码与帧间隔，按线速计算占用时间
)

// frame 是带 virtio_net_hdr 的 IPv4 聚合包。
type frame struct {
	b       []byte // 含 vnet 头
	ihl     int
	hdr     int // vnet 头之后，IP + TCP/UDP 头的长度
	gsoSize int
	kind    byte
}

func parseFrame(b []byte) (f frame, ok bool) {
	if len(b) < vnetHdr+20 || b[vnetHdr]>>4 != 4 {
		return f, false
	}
	f.b, f.kind = b, b[1]
	f.gsoSize = int(binary.NativeEndian.Uint16(b[4:]))
	ip := b[vnetHdr:]
	f.ihl = int(ip[0]&15) * 4
	switch f.kind &^ 0x80 { // 0x80 = ECN
	case gsoTCPv4:
		f.hdr = f.ihl + int(ip[f.ihl+12]>>4)*4
	case gsoUDPL4:
		f.hdr = f.ihl + 8
	default:
		f.gsoSize, f.hdr = 0, 0
	}
	return f, true
}

func (f *frame) segments() int {
	if f.gsoSize == 0 {
		return 1
	}
	return max(1, (len(f.b)-vnetHdr-f.hdr+f.gsoSize-1)/f.gsoSize)
}

// segBytes 返回第 i 个段在 IP 层的长度。
func (f *frame) segBytes(i int) int {
	if f.gsoSize == 0 {
		return len(f.b) - vnetHdr
	}
	return f.hdr + min(f.gsoSize, len(f.b)-vnetHdr-f.hdr-i*f.gsoSize)
}

// extract 把第 [from, to) 段组成新的聚合包写入 dst，返回长度。
// 接收端本机协议栈把 NEEDS_CSUM 的包视为校验已通过，因此传输层校验和无需重算。
func (f *frame) extract(dst []byte, from, to int) int {
	ip := f.b[vnetHdr:]
	start := f.hdr + from*f.gsoSize
	end := min(len(ip), f.hdr+to*f.gsoSize)
	copy(dst, f.b[:vnetHdr+f.hdr])
	n := vnetHdr + f.hdr + copy(dst[vnetHdr+f.hdr:], ip[start:end])
	if to-from == 1 {
		dst[1] = gsoNone
		binary.NativeEndian.PutUint16(dst[4:], 0)
	}
	o := dst[vnetHdr:n]
	binary.BigEndian.PutUint16(o[2:], uint16(len(o)))
	binary.BigEndian.PutUint16(o[4:], binary.BigEndian.Uint16(ip[4:])+uint16(from))
	o[10], o[11] = 0, 0
	sum := uint32(0)
	for i := 0; i < f.ihl; i += 2 {
		sum += uint32(binary.BigEndian.Uint16(o[i:]))
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	binary.BigEndian.PutUint16(o[10:], ^uint16(sum))
	if f.kind&^0x80 == gsoTCPv4 {
		t := o[f.ihl:]
		binary.BigEndian.PutUint32(t[4:], binary.BigEndian.Uint32(ip[f.ihl+4:])+uint32(from*f.gsoSize))
		if end < len(ip) { // FIN、PSH 只属于最后一段
			t[13] &^= 0x09
		}
	} else {
		binary.BigEndian.PutUint16(o[f.ihl+4:], uint16(len(o)-f.ihl))
	}
	return n
}

func (d *direction) take(n int) []byte { // 持锁调用
	pool, size := &d.free, 2048
	if n > 2048 {
		pool, size = &d.big, maxGSO
	}
	if l := len(*pool); l > 0 {
		b := (*pool)[l-1]
		*pool = (*pool)[:l-1]
		return b[:cap(b)]
	}
	return make([]byte, size)
}

func (d *direction) readerGSO() {
	var linkFree, lastDue int64
	buf := make([]byte, maxGSO)
	type span struct{ from, to int }
	var spans []span
	for {
		n, err := unix.Read(d.src, buf)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			if err == unix.EIO {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			log.Printf("%s read: %v", d.name, err)
			return
		}
		f, ok := parseFrame(buf[:n])
		if !ok {
			continue
		}
		segs := f.segments()
		d.c.In.Add(uint64(segs))
		now := nowNs()
		linkFree = max(linkFree, now)
		spans = spans[:0]
		for i := 0; i < segs; i++ {
			if d.lost() {
				d.c.LossDrop.Add(1)
				continue
			}
			if d.p.RateBps > 0 {
				if float64(linkFree-now) > d.p.QueueMs*1e6 {
					d.c.QueueDrop.Add(1)
					continue
				}
				linkFree += int64(float64((f.segBytes(i)+ethExtra)*8) / d.p.RateBps * 1e9)
			}
			if l := len(spans); l > 0 && spans[l-1].to == i {
				spans[l-1].to++
			} else {
				spans = append(spans, span{i, i + 1})
			}
		}
		if len(spans) == 0 {
			continue
		}
		due := linkFree + int64(d.p.Delay)
		if d.p.Jitter > 0 {
			due += rand.Int64N(int64(d.p.Jitter))
		}
		due = max(due, lastDue)
		lastDue = due

		d.mu.Lock()
		if len(spans) == 1 && spans[0].to-spans[0].from == segs {
			if n > 2048 { // 大包直接交换缓冲，省一次拷贝
				b := d.take(maxGSO)
				d.q = append(d.q, pkt{buf: buf, n: n, due: due})
				buf = b
			} else {
				b := d.take(n)
				copy(b, buf[:n])
				d.q = append(d.q, pkt{buf: b, n: n, due: due})
			}
		} else {
			for _, s := range spans {
				b := d.take(vnetHdr + f.hdr + (s.to-s.from)*f.gsoSize)
				d.q = append(d.q, pkt{buf: b, n: f.extract(b, s.from, s.to), due: due})
			}
		}
		d.mu.Unlock()
		d.cond.Signal()
	}
}
