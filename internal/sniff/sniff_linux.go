//go:build linux

package sniff

import (
	"encoding/binary"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"t2d/internal/cpuload"
)

const (
	recvBuffer = 16 << 20
	slots      = 32
	slotSize   = 65536 + 256 // GRO 聚合后的最大 IP 包
	// coalesce 是包速较高时两次读取之间的间隔：以至多 1ms 的时延换取数量级更少的唤醒。
	coalesce = time.Millisecond
)

// Supported 报告当前进程是否有权限使用旁路读取。
var Supported = sync.OnceValue(func() bool {
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return false
	}
	unix.Close(fd)
	return true
})

var (
	mu   sync.Mutex
	taps = map[group]*tap{}
)

// tap 是一组连接共用的旁路读取器。多核机器上开多个套接字，由内核按流哈希分发（PACKET_FANOUT），
// 同一条连接通常落在同一个协程上；万兆流量下单个协程来不及解码。
type tap struct {
	g     group
	socks []*os.File
	mu    sync.RWMutex
	flows map[key]Handler
}

func (t *tap) close() {
	for _, f := range t.socks {
		f.Close()
	}
}

// maxReaders 是单个 tap 的最大读取协程数。
const maxReaders = 4

var fanoutID atomic.Uint32

// Attach 开始旁路读取一条连接，返回的函数用于停止。
func Attach(f Flow, h Handler) (detach func(), err error) {
	g, k := f.group(), f.key()
	mu.Lock()
	defer mu.Unlock()
	t := taps[g]
	if t == nil {
		if t, err = open(g); err != nil {
			return nil, err
		}
		taps[g] = t
	}
	t.mu.Lock()
	t.flows[k] = h
	t.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			mu.Lock()
			defer mu.Unlock()
			t.mu.Lock()
			if t.flows[k] == h {
				delete(t.flows, k)
			}
			empty := len(t.flows) == 0
			t.mu.Unlock()
			if empty && taps[g] == t {
				delete(taps, g)
				t.close()
			}
		})
	}, nil
}

func htons(v uint16) uint16 {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	return binary.NativeEndian.Uint16(b[:])
}

// filter 生成只放行目标连接组的 BPF 程序（偏移从 IP 头开始）。
func filter(g group) []unix.SockFilter {
	const (
		ldW    = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		ldH    = unix.BPF_LD | unix.BPF_H | unix.BPF_ABS
		ldB    = unix.BPF_LD | unix.BPF_B | unix.BPF_ABS
		ldHi   = unix.BPF_LD | unix.BPF_H | unix.BPF_IND
		ldxM   = unix.BPF_LDX | unix.BPF_B | unix.BPF_MSH
		jeq    = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		jset   = unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K
		ret    = unix.BPF_RET | unix.BPF_K
		reject = 0xff // 占位，最后改写为跳到拒绝指令的偏移
	)
	var p []unix.SockFilter
	ld := func(code uint16, off uint32) { p = append(p, unix.SockFilter{Code: code, K: off}) }
	eq := func(v uint32) { p = append(p, unix.SockFilter{Code: jeq, K: v, Jf: reject}) }
	portOff := uint32(0) // 远端端口即源端口
	if g.local {
		portOff = 2
	}
	if !g.v6 {
		ld(ldB, 9)
		eq(unix.IPPROTO_TCP)
		if !g.local {
			a := g.addr.As4()
			ld(ldW, 12)
			eq(binary.BigEndian.Uint32(a[:]))
		}
		ld(ldH, 6)
		p = append(p, unix.SockFilter{Code: jset, K: 0x1fff, Jt: reject}) // 非首分片没有 TCP 头
		ld(ldxM, 0)
		ld(ldHi, portOff)
	} else {
		ld(ldB, 6)
		eq(unix.IPPROTO_TCP)
		if !g.local {
			a := g.addr.As16()
			for i := 0; i < 16; i += 4 {
				ld(ldW, uint32(8+i))
				eq(binary.BigEndian.Uint32(a[i:]))
			}
		}
		ld(ldH, 40+portOff)
	}
	eq(uint32(g.port))
	accept := len(p)
	p = append(p, unix.SockFilter{Code: ret, K: 0x40000}, unix.SockFilter{Code: ret, K: 0})
	for i := range p[:accept] {
		off := uint8(accept - i)
		if p[i].Jf == reject {
			p[i].Jf = off
		}
		if p[i].Jt == reject {
			p[i].Jt = off
		}
	}
	return p
}

func open(g group) (*tap, error) {
	t := &tap{g: g, flows: map[key]Handler{}}
	readers := min(maxReaders, cpuload.Procs)
	id := int(fanoutID.Add(1)+uint32(os.Getpid())) & 0xffff
	for i := 0; i < readers; i++ {
		f, err := openSocket(g, id, readers > 1)
		if err != nil {
			if i > 0 {
				break // 分流不可用时退回单个读取器
			}
			return nil, err
		}
		rc, err := f.SyscallConn()
		if err != nil {
			f.Close()
			t.close()
			return nil, err
		}
		t.socks = append(t.socks, f)
		go t.run(rc)
	}
	return t, nil
}

func openSocket(g group, id int, fanout bool) (*os.File, error) {
	proto := uint16(unix.ETH_P_IP)
	if g.v6 {
		proto = unix.ETH_P_IPV6
	}
	// 先以协议 0 创建（不接收任何包），装好过滤器再绑定协议，避免收到无关流量。
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, os.NewSyscallError("socket", err)
	}
	prog := filter(g)
	if err := unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}); err != nil {
		unix.Close(fd)
		return nil, os.NewSyscallError("attach filter", err)
	}
	if unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, recvBuffer) != nil {
		_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, recvBuffer)
	}
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: htons(proto)}); err != nil {
		unix.Close(fd)
		return nil, os.NewSyscallError("bind", err)
	}
	if fanout {
		if err := unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_FANOUT, id|unix.PACKET_FANOUT_HASH<<16); err != nil {
			unix.Close(fd)
			return nil, os.NewSyscallError("packet fanout", err)
		}
	}
	return os.NewFile(uintptr(fd), "t2d-sniff"), nil
}

type mmsghdr struct {
	hdr unix.Msghdr
	n   uint32
}

func (t *tap) run(rc syscall.RawConn) {
	mem := make([]byte, slots*slotSize)
	hdrs := make([]mmsghdr, slots)
	iovs := make([]unix.Iovec, slots)
	for i := range hdrs {
		iovs[i].Base = &mem[i*slotSize]
		iovs[i].SetLen(slotSize)
		hdrs[i].hdr.Iov = &iovs[i]
		hdrs[i].hdr.SetIovlen(1)
	}
	var (
		n     int
		errno syscall.Errno
	)
	recv := func(fd uintptr) bool {
		for {
			r, _, e := unix.Syscall6(unix.SYS_RECVMMSG, fd, uintptr(unsafe.Pointer(&hdrs[0])), slots, unix.MSG_DONTWAIT, 0, 0)
			if e == unix.EINTR {
				continue
			}
			n, errno = int(r), e
			return e != unix.EAGAIN
		}
	}
	var touched []Handler
	for {
		if err := rc.Read(recv); err != nil {
			return
		}
		if errno != 0 {
			if errno == unix.ENETDOWN {
				continue
			}
			return
		}
		for i := 0; i < n; i++ {
			k, payload := parse(mem[i*slotSize:i*slotSize+int(hdrs[i].n)], t.g.v6)
			if len(payload) == 0 {
				continue
			}
			t.mu.RLock()
			h := t.flows[k]
			t.mu.RUnlock()
			if h == nil {
				continue
			}
			h.Segment(payload)
			known := false
			for _, v := range touched {
				known = known || v == h
			}
			if !known {
				touched = append(touched, h)
			}
		}
		for i, h := range touched {
			h.Flush()
			touched[i] = nil
		}
		touched = touched[:0]
		if n > 1 && n < slots { // 单个包立即处理以保证稀疏流时延，成批到达时才合并
			time.Sleep(coalesce)
		}
	}
}

func parse(b []byte, v6 bool) (k key, payload []byte) {
	var ihl, end int
	var src netip.Addr
	if v6 {
		if len(b) < 60 {
			return
		}
		ihl, end = 40, 40+int(binary.BigEndian.Uint16(b[4:]))
		src = netip.AddrFrom16([16]byte(b[8:24]))
	} else {
		if len(b) < 40 {
			return
		}
		ihl, end = int(b[0]&0x0f)*4, int(binary.BigEndian.Uint16(b[2:]))
		src = netip.AddrFrom4([4]byte(b[12:16]))
	}
	if end <= ihl || end > len(b) { // BIG TCP 的长度字段为 0
		end = len(b)
	}
	if end < ihl+20 {
		return
	}
	tcp := b[ihl:end]
	off := int(tcp[12]>>4) * 4
	if off < 20 || off >= len(tcp) {
		return
	}
	k = key{netip.AddrPortFrom(src, binary.BigEndian.Uint16(tcp)), binary.BigEndian.Uint16(tcp[2:])}
	return k, tcp[off:]
}
