// Package udpio 提供批量 UDP 收发。
//
// 在 Linux 上使用 recvmmsg/sendmmsg，并在内核支持时启用 UDP GRO/GSO：
// 一次系统调用处理几十个数据报，是降低 UDP 转发 CPU 消耗的关键。
// 其它平台退化为逐包收发，语义保持一致。
package udpio

import (
	"errors"
	"net"
	"net/netip"
	"sync/atomic"
	"syscall"

	"t2d/internal/bufpool"
)

const (
	// rxSlots 是一次批量接收的最大消息数。
	rxSlots = 64
	// rxSlotSize 是每个接收槽的大小；启用 GRO 后内核会把多个数据报聚合进同一个槽。
	rxSlotSize = 65536
	// rxBudget 限制一次批量接收的总字节数，使刚读入的数据在处理完之前仍留在 L2 缓存中。
	// 一次读满 64 个聚合包有 4MB，处理到后面时前面的数据早已被挤出缓存，每个包都要付出多次缓存未命中。
	rxBudget = 512 << 10
	// rxShareMin：聚合包超过这个大小才允许接收方直接引用，避免几个小包长期占住整块内存。
	rxShareMin = rxSlotSize / 4
	// txMaxMsgs 是一次批量发送的最大消息数。
	txMaxMsgs = 64
	// txMaxPackets 是一次批量发送内最多携带的数据报数。
	txMaxPackets = 512
	// gsoMaxSegments / gsoMaxBytes 是单个 GSO 消息的上限（与内核 UDP_MAX_SEGMENTS 对齐的保守值）。
	gsoMaxSegments = 64
	gsoMaxBytes    = 65000
)

// Conn 是对 *net.UDPConn 的批量收发封装。
type Conn struct {
	uc  *net.UDPConn
	rc  syscall.RawConn
	v6  bool
	gro bool
	gso atomic.Bool
	// pktinfo 表示监听在通配地址上，需要记录每个包到达的本地地址并从同一地址回复。
	pktinfo bool
}

// UDPConn 返回底层连接。
func (c *Conn) UDPConn() *net.UDPConn { return c.uc }

// Close 关闭底层连接。
func (c *Conn) Close() error { return c.uc.Close() }

// GSO 报告当前是否使用 GSO 发送。
func (c *Conn) GSO() bool { return c.gso.Load() }

// GRO 报告当前是否使用 GRO 接收。
func (c *Conn) GRO() bool { return c.gro }

// Local 是数据报到达本机时的目的地址；零值表示未知或无需指定。
//
// 监听通配地址的主机往往有多个地址（IPv6 尤其如此：稳定地址、临时地址、多个前缀并存）。
// 若由内核按路由自行选择回包的源地址，就可能与对端访问的地址不同，对端会当成陌生来源而丢弃。
type Local struct {
	Addr netip.Addr
	// Index 仅在 Addr 为链路本地地址时有意义：同一地址可能存在于多块网卡。
	Index uint32
}

// Packet 是一个收到的数据报，仅在回调期间有效。
type Packet struct {
	Data  []byte
	From  netip.AddrPort
	Local Local
	// Owner 为 nil 时，需要保留 Data 则必须复制；
	// 非 nil 时可以对它 Retain 来继续持有 Data，用完后 Release，从而省去一次复制。
	Owner *bufpool.Chunk
}

// PacketFunc 处理一个收到的数据报。
type PacketFunc func(p *Packet)

// Listen 监听本地 UDP 地址。
func Listen(addr *net.UDPAddr, bufferSize int) (*Conn, error) {
	uc, err := net.ListenUDP(networkFor(addr), addr)
	if err != nil {
		return nil, err
	}
	return wrap(uc, bufferSize, addr == nil || addr.IP == nil || addr.IP.IsUnspecified())
}

// Dial 创建一个已连接的 UDP 套接字。
func Dial(addr *net.UDPAddr, bufferSize int) (*Conn, error) {
	uc, err := net.DialUDP(networkFor(addr), nil, addr)
	if err != nil {
		return nil, err
	}
	return wrap(uc, bufferSize, false)
}

func networkFor(addr *net.UDPAddr) string {
	if addr != nil && addr.IP != nil && addr.IP.To4() != nil {
		return "udp4"
	}
	return "udp"
}

func wrap(uc *net.UDPConn, bufferSize int, wildcard bool) (*Conn, error) {
	rc, err := uc.SyscallConn()
	if err != nil {
		uc.Close()
		return nil, err
	}
	c := &Conn{uc: uc, rc: rc, pktinfo: wildcard}
	c.init(bufferSize)
	return c, nil
}

// IsClosed 判断错误是否由本地关闭套接字引起。
func IsClosed(err error) bool { return errors.Is(err, net.ErrClosed) }
