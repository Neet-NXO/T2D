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

const oobSize = 128 // 放得下 UDP_GRO/UDP_SEGMENT 加上 IPv4 与 IPv6 两种 PKTINFO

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
		if c.pktinfo {
			// 双栈套接字上，来自 IPv4 的包也以 IPV6_PKTINFO（映射地址）上报
			if c.v6 {
				c.pktinfo = unix.SetsockoptInt(s, unix.IPPROTO_IPV6, unix.IPV6_RECVPKTINFO, 1) == nil
			} else {
				c.pktinfo = unix.SetsockoptInt(s, unix.IPPROTO_IP, unix.IP_PKTINFO, 1) == nil
			}
		}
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

	pkt      Packet
	scope    uint32 // 最近一次换算的链路本地作用域及其网卡名
	scopeStr string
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
		p := &r.pkt
		p.From = r.source(&b.names[i], m.hdr.Namelen)
		seg := p.parseControl(b.oobs[i][:min(int(m.hdr.Controllen), oobSize)])
		if seg <= 0 || seg >= len(data) {
			p.Data, p.Owner = data, nil
			fn(p)
			count++
			continue
		}
		p.Owner = chunk
		if len(data) < rxShareMin {
			p.Owner = nil
		}
		for len(data) > 0 {
			l := min(seg, len(data))
			p.Data = data[:l:l]
			fn(p)
			data = data[l:]
			count++
		}
		if p.Owner != nil && chunk.Shared() { // 已被引用：放手，下次补一块新的
			chunk.Release()
			b.slots[i] = nil
		}
	}
	r.pkt = Packet{}
	r.avg = total / max(r.n, 1)
	r.b = nil
	rxPool.Put(b)
	return count, nil
}

// parseControl 解析控制消息：记录本地地址，返回 GRO 分段大小（0 表示未聚合）。
func (p *Packet) parseControl(oob []byte) (seg int) {
	p.Local = Local{}
	hdrLen := unix.CmsgLen(0)
	for len(oob) >= hdrLen {
		h := (*unix.Cmsghdr)(unsafe.Pointer(&oob[0]))
		l := int(h.Len)
		if l < hdrLen || l > len(oob) {
			return seg
		}
		data := oob[hdrLen:l]
		switch {
		case h.Level == unix.IPPROTO_UDP && h.Type == unix.UDP_GRO && len(data) >= 2:
			seg = int(binary.NativeEndian.Uint16(data))
		case h.Level == unix.IPPROTO_IPV6 && h.Type == unix.IPV6_PKTINFO && len(data) >= unix.SizeofInet6Pktinfo:
			p.Local.Addr = netip.AddrFrom16([16]byte(data[:16])).Unmap()
			if p.Local.Addr.IsLinkLocalUnicast() {
				p.Local.Index = binary.NativeEndian.Uint32(data[16:])
			}
		case h.Level == unix.IPPROTO_IP && h.Type == unix.IP_PKTINFO && len(data) >= unix.SizeofInet4Pktinfo:
			p.Local.Addr = netip.AddrFrom4([4]byte(data[4:8])) // ipi_spec_dst：本机地址
		}
		next := unix.CmsgSpace(l - hdrLen)
		if next >= len(oob) {
			return seg
		}
		oob = oob[next:]
	}
	return seg
}

func (r *Rx) source(sa *unix.RawSockaddrInet6, namelen uint32) netip.AddrPort {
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
	if sa.Scope_id != 0 && addr.Is6() { // 只有链路本地地址带作用域；网卡名换算需要系统调用，缓存最近一次
		if sa.Scope_id != r.scope {
			r.scope, r.scopeStr = sa.Scope_id, zoneName(sa.Scope_id)
		}
		addr = addr.WithZone(r.scopeStr)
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

	src    []byte // 指定源地址的控制消息，空表示由内核选择
	srcBuf [oobSize / 2]byte
	srcOf  Local
	zone   string // 最近一次换算的网卡名及其编号
	zoneID uint32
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
// from 指定源地址（通常取自收到的 Packet.Local），零值表示由内核选择。
// 返回成功发送的数据报数，以及遇到的最后一个错误（单包错误不会中断整批）。
func (t *Tx) Send(pkts [][]byte, to netip.AddrPort, from Local) (int, error) {
	var namelen uint32
	if to.IsValid() {
		namelen = t.setName(to)
	}
	t.setSource(from)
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
			noSource := len(t.src) > 0 && isSourceError(t.errno)
			if noSource || t.segs[t.first] > 1 && isGSOError(t.errno) {
				if noSource {
					t.src = nil // 该地址已从本机移除（例如 IPv6 临时地址过期）：本次改由内核选择
				} else {
					// 路径或网卡不支持 GSO：永久退回普通发送
					t.c.gso.Store(false)
				}
				used = 0 // 重发本条及其后的数据报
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

func isSourceError(e syscall.Errno) bool {
	return e == unix.EINVAL || e == unix.EADDRNOTAVAIL || e == unix.ENETUNREACH || e == unix.ENODEV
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
		oob := t.oobs[msgs][:]
		n := copy(oob, t.src)
		if used-start > 1 {
			n += putCmsg(oob[n:], unix.IPPROTO_UDP, unix.UDP_SEGMENT, 2, func(d []byte) { binary.NativeEndian.PutUint16(d, uint16(seg)) })
		}
		if n > 0 {
			h.Control = &oob[0]
		} else {
			h.Control = nil
		}
		h.SetControllen(n)
		t.segs[msgs] = used - start
		msgs++
	}
	t.count = msgs
	return used
}

// putCmsg 写入一个控制消息，返回占用的空间。
func putCmsg(b []byte, level, typ int32, size int, fill func([]byte)) int {
	h := (*unix.Cmsghdr)(unsafe.Pointer(&b[0]))
	h.Level, h.Type = level, typ
	h.SetLen(unix.CmsgLen(size))
	fill(b[unix.CmsgLen(0):unix.CmsgLen(size)])
	return unix.CmsgSpace(size)
}

// setSource 准备指定源地址的控制消息；地址不变时复用。
func (t *Tx) setSource(from Local) {
	if !from.Addr.IsValid() {
		t.src = nil
		return
	}
	if from == t.srcOf && len(t.src) > 0 {
		return
	}
	t.srcOf = from
	clear(t.srcBuf[:])
	var n int
	if t.c.v6 {
		n = putCmsg(t.srcBuf[:], unix.IPPROTO_IPV6, unix.IPV6_PKTINFO, unix.SizeofInet6Pktinfo, func(d []byte) {
			a := from.Addr.As16()
			copy(d, a[:])
			binary.NativeEndian.PutUint32(d[16:], from.Index)
		})
	} else {
		n = putCmsg(t.srcBuf[:], unix.IPPROTO_IP, unix.IP_PKTINFO, unix.SizeofInet4Pktinfo, func(d []byte) {
			a := from.Addr.Unmap().As4()
			copy(d[4:], a[:])
		})
	}
	t.src = t.srcBuf[:n]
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
	t.name.Scope_id = 0
	if z := addr.Zone(); z != "" {
		if z != t.zone {
			t.zone, t.zoneID = z, zoneID(z)
		}
		t.name.Scope_id = t.zoneID
	}
	putPort(&t.name.Port, to.Port())
	return unix.SizeofSockaddrInet6
}

func putPort(dst *uint16, port uint16) {
	p := (*[2]byte)(unsafe.Pointer(dst))
	p[0], p[1] = byte(port>>8), byte(port)
}
