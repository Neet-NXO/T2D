//go:build linux

package udpio

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"t2d/internal/bufpool"
)

// mmsghdr 对应内核 struct mmsghdr；尾部填充由 Go 的对齐规则自动补齐。
type mmsghdr struct {
	hdr unix.Msghdr
	n   uint32
}

const oobSize = 64 // 足够放下一个 UDP_SEGMENT / UDP_GRO cmsg

func (c *Conn) init(bufferSize int) {
	_ = c.rc.Control(func(fd uintptr) {
		s := int(fd)
		if domain, err := unix.GetsockoptInt(s, unix.SOL_SOCKET, unix.SO_DOMAIN); err == nil {
			c.v6 = domain == unix.AF_INET6
		}
		// *FORCE 需要 CAP_NET_ADMIN，可突破 net.core.{r,w}mem_max；失败时退回普通设置。
		if unix.SetsockoptInt(s, unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, bufferSize) != nil {
			_ = unix.SetsockoptInt(s, unix.SOL_SOCKET, unix.SO_RCVBUF, bufferSize)
		}
		if unix.SetsockoptInt(s, unix.SOL_SOCKET, unix.SO_SNDBUFFORCE, bufferSize) != nil {
			_ = unix.SetsockoptInt(s, unix.SOL_SOCKET, unix.SO_SNDBUF, bufferSize)
		}
		c.gro = unix.SetsockoptInt(s, unix.IPPROTO_UDP, unix.UDP_GRO, 1) == nil
		_, err := unix.GetsockoptInt(s, unix.IPPROTO_UDP, unix.UDP_SEGMENT)
		c.gso.Store(err == nil)
	})
}

// ---------------------------------------------------------------- 接收

type rxBatch struct {
	slots [rxSlots]*bufpool.Chunk
	hdrs  [rxSlots]mmsghdr
	iovs  [rxSlots]unix.Iovec
	names [rxSlots]unix.RawSockaddrInet6
	oobs  [rxSlots][oobSize]byte
}

// 接收批次较大，空闲会话不应占用；因此用池共享，只有真正有数据时才持有。
var rxPool = sync.Pool{New: func() any {
	b := &rxBatch{}
	for i := range b.hdrs {
		b.iovs[i].SetLen(rxSlotSize)
		h := &b.hdrs[i].hdr
		h.Iov = &b.iovs[i]
		h.SetIovlen(1)
		h.Name = (*byte)(unsafe.Pointer(&b.names[i]))
		h.Control = &b.oobs[i][0]
	}
	return b
}}

// slot 返回第 i 个接收槽，必要时补充新的缓冲块。
func (b *rxBatch) slot(i int) *bufpool.Chunk {
	if b.slots[i] == nil {
		b.slots[i] = bufpool.Get(rxSlotSize)
		b.iovs[i].Base = &b.slots[i].Bytes()[0]
	}
	return b.slots[i]
}

// Rx 是单个读协程使用的接收状态，不可并发使用。
type Rx struct {
	c   *Conn
	b   *rxBatch
	n   int
	avg int // 最近的平均消息大小，用于决定下一批读多少条
	err error
	fn  func(fd uintptr) bool
}

// NewRx 创建接收状态。
func (c *Conn) NewRx() *Rx {
	r := &Rx{c: c}
	r.fn = r.recv
	return r
}

func (r *Rx) recv(fd uintptr) bool {
	b := rxPool.Get().(*rxBatch)
	want := min(max(rxBudget/max(r.avg, 1), 4), rxSlots)
	for i := 0; i < want; i++ {
		b.slot(i)
		h := &b.hdrs[i].hdr
		h.Namelen = unix.SizeofSockaddrInet6
		h.SetControllen(oobSize)
	}
	for {
		n, _, e := unix.Syscall6(unix.SYS_RECVMMSG, fd, uintptr(unsafe.Pointer(&b.hdrs[0])),
			uintptr(want), unix.MSG_DONTWAIT, 0, 0)
		switch e {
		case 0:
			r.b, r.n, r.err = b, int(n), nil
			return true
		case unix.EINTR:
			continue
		case unix.EAGAIN:
			rxPool.Put(b)
			return false
		default:
			rxPool.Put(b)
			r.b, r.n, r.err = nil, 0, e
			return true
		}
	}
}

// Read 阻塞直到至少收到一个数据报，并对每个数据报调用 fn，返回数据报个数。
// 每批处理完后调用方可以做一次性收尾（例如统一唤醒发送端）。
func (r *Rx) Read(fn PacketFunc) (int, error) {
	if err := r.c.rc.Read(r.fn); err != nil {
		return 0, err
	}
	if r.err != nil {
		return 0, r.err
	}
	count, total := 0, 0
	b := r.b
	for i := 0; i < r.n; i++ {
		m := &b.hdrs[i]
		chunk := b.slots[i]
		data := chunk.Bytes()[:m.n]
		total += len(data)
		from := parseSockaddr(&b.names[i], m.hdr.Namelen)
		seg := groSegment(b.oobs[i][:], int(m.hdr.Controllen))
		if seg <= 0 || seg >= len(data) {
			fn(data, from, nil)
			count++
			continue
		}
		owner := chunk
		if len(data) < rxShareMin {
			owner = nil
		}
		for len(data) > 0 {
			l := min(seg, len(data))
			fn(data[:l:l], from, owner)
			data = data[l:]
			count++
		}
		if owner != nil && owner.Shared() { // 已被引用：放手，下次补一块新的
			owner.Release()
			b.slots[i] = nil
		}
	}
	r.avg = total / max(r.n, 1)
	r.b = nil
	rxPool.Put(b)
	return count, nil
}

func groSegment(oob []byte, controllen int) int {
	hdrLen := unix.CmsgLen(0)
	if controllen < hdrLen+2 {
		return 0
	}
	h := (*unix.Cmsghdr)(unsafe.Pointer(&oob[0]))
	if h.Level == unix.IPPROTO_UDP && h.Type == unix.UDP_GRO {
		return int(binary.NativeEndian.Uint16(oob[hdrLen:]))
	}
	return 0
}

func parseSockaddr(sa *unix.RawSockaddrInet6, namelen uint32) netip.AddrPort {
	if namelen == 0 {
		return netip.AddrPort{}
	}
	port := (*[2]byte)(unsafe.Pointer(&sa.Port))
	p := uint16(port[0])<<8 | uint16(port[1])
	if sa.Family == unix.AF_INET {
		sa4 := (*unix.RawSockaddrInet4)(unsafe.Pointer(sa))
		return netip.AddrPortFrom(netip.AddrFrom4(sa4.Addr), p)
	}
	addr := netip.AddrFrom16(sa.Addr).Unmap()
	if sa.Scope_id != 0 && addr.Is6() {
		addr = addr.WithZone(zoneName(sa.Scope_id))
	}
	return netip.AddrPortFrom(addr, p)
}

// ---------------------------------------------------------------- 发送

// Tx 是批量发送状态，不可并发使用。
type Tx struct {
	c     *Conn
	hdrs  [txMaxMsgs]mmsghdr
	iovs  [txMaxPackets]unix.Iovec
	oobs  [txMaxMsgs][oobSize]byte
	segs  [txMaxMsgs]int // 每条消息包含的数据报数
	name  unix.RawSockaddrInet6
	first int
	count int
	sent  int
	errno syscall.Errno
	fn    func(fd uintptr) bool
}

// NewTx 创建发送状态。
func (c *Conn) NewTx() *Tx {
	t := &Tx{c: c}
	t.fn = t.send
	return t
}

func (t *Tx) send(fd uintptr) bool {
	for {
		n, _, e := unix.Syscall6(unix.SYS_SENDMMSG, fd, uintptr(unsafe.Pointer(&t.hdrs[t.first])),
			uintptr(t.count-t.first), unix.MSG_DONTWAIT, 0, 0)
		switch e {
		case 0:
			t.sent, t.errno = int(n), 0
			return true
		case unix.EINTR:
			continue
		case unix.EAGAIN:
			return false
		default:
			t.sent, t.errno = 0, e
			return true
		}
	}
}

// Send 把一组数据报发往同一目的地址；to 无效时表示套接字已连接。
// 返回成功发送的数据报数，以及遇到的最后一个错误（单包错误不会中断整批）。
func (t *Tx) Send(pkts [][]byte, to netip.AddrPort) (int, error) {
	var namelen uint32
	if to.IsValid() {
		namelen = t.setName(to)
	}
	done := 0
	var lastErr error
	for len(pkts) > 0 {
		used := t.build(pkts, namelen)
		t.first = 0
		refused := false
		for t.first < t.count {
			if err := t.c.rc.Write(t.fn); err != nil {
				return done, err
			}
			if t.errno == 0 {
				for i := t.first; i < t.first+t.sent; i++ {
					done += t.segs[i]
				}
				t.first += t.sent
				refused = false
				continue
			}
			// 已连接 UDP 会把上一个包触发的 ICMP 错误挂在本次发送上，本次数据其实没有发出，重试一次即可。
			if t.errno == unix.ECONNREFUSED && !refused {
				refused = true
				continue
			}
			lastErr = t.errno
			if t.segs[t.first] > 1 && isGSOError(t.errno) {
				// 路径或网卡不支持 GSO：永久退回普通发送，并重发本条及其后的数据报。
				t.c.gso.Store(false)
				used = 0
				for i := 0; i < t.first; i++ {
					used += t.segs[i]
				}
				lastErr = nil
				break
			}
			t.first++
			refused = false
		}
		pkts = pkts[used:]
	}
	return done, lastErr
}

func isGSOError(e syscall.Errno) bool {
	return errors.Is(e, unix.EIO) || errors.Is(e, unix.EINVAL) || errors.Is(e, unix.EMSGSIZE) || errors.Is(e, unix.EOPNOTSUPP)
}

func (t *Tx) build(pkts [][]byte, namelen uint32) int {
	gso := t.c.gso.Load()
	used, msgs := 0, 0
	for msgs < txMaxMsgs && used < len(pkts) && used < txMaxPackets {
		start, seg, total := used, len(pkts[used]), 0
		for used < len(pkts) && used < txMaxPackets {
			l := len(pkts[used])
			if used > start {
				if !gso || seg == 0 || l == 0 || l > seg || used-start >= gsoMaxSegments || total+l > gsoMaxBytes {
					break
				}
			}
			iov := &t.iovs[used]
			if l > 0 {
				iov.Base = &pkts[used][0]
			} else {
				iov.Base = nil
			}
			iov.SetLen(l)
			total += l
			used++
			if l < seg {
				break // 较短的数据报只能作为 GSO 的最后一段
			}
		}
		h := &t.hdrs[msgs].hdr
		h.Iov = &t.iovs[start]
		h.SetIovlen(used - start)
		if namelen > 0 {
			h.Name = (*byte)(unsafe.Pointer(&t.name))
		} else {
			h.Name = nil
		}
		h.Namelen = namelen
		if used-start > 1 {
			oob := t.oobs[msgs][:]
			ch := (*unix.Cmsghdr)(unsafe.Pointer(&oob[0]))
			ch.Level = unix.IPPROTO_UDP
			ch.Type = unix.UDP_SEGMENT
			ch.SetLen(unix.CmsgLen(2))
			binary.NativeEndian.PutUint16(oob[unix.CmsgLen(0):], uint16(seg))
			h.Control = &oob[0]
			h.SetControllen(unix.CmsgSpace(2))
		} else {
			h.Control = nil
			h.SetControllen(0)
		}
		t.segs[msgs] = used - start
		msgs++
	}
	t.count = msgs
	return used
}

func (t *Tx) setName(to netip.AddrPort) uint32 {
	addr := to.Addr()
	if !t.c.v6 {
		sa := (*unix.RawSockaddrInet4)(unsafe.Pointer(&t.name))
		sa.Family = unix.AF_INET
		sa.Addr = addr.Unmap().As4()
		putPort(&sa.Port, to.Port())
		return unix.SizeofSockaddrInet4
	}
	t.name.Family = unix.AF_INET6
	t.name.Addr = addr.As16()
	t.name.Scope_id = zoneID(addr.Zone())
	putPort(&t.name.Port, to.Port())
	return unix.SizeofSockaddrInet6
}

func putPort(dst *uint16, port uint16) {
	p := (*[2]byte)(unsafe.Pointer(dst))
	p[0], p[1] = byte(port>>8), byte(port)
}
