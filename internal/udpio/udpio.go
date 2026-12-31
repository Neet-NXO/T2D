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
)

const (
	// rxSlots 是一次批量接收的最大消息数。
	rxSlots = 64
	// rxSlotSize 是每个接收槽的大小；启用 GRO 后内核会把多个数据报聚合进同一个槽。
	rxSlotSize = 65536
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
}

// UDPConn 返回底层连接。
func (c *Conn) UDPConn() *net.UDPConn { return c.uc }

// Close 关闭底层连接。
func (c *Conn) Close() error { return c.uc.Close() }

// GSO 报告当前是否使用 GSO 发送。
func (c *Conn) GSO() bool { return c.gso.Load() }

// GRO 报告当前是否使用 GRO 接收。
func (c *Conn) GRO() bool { return c.gro }

// PacketFunc 处理一个收到的数据报；pkt 仅在回调期间有效。
type PacketFunc func(pkt []byte, from netip.AddrPort)

// Listen 监听本地 UDP 地址。
func Listen(addr *net.UDPAddr, bufferSize int) (*Conn, error) {
	uc, err := net.ListenUDP(networkFor(addr), addr)
	if err != nil {
		return nil, err
	}
	return wrap(uc, bufferSize)
}

// Dial 创建一个已连接的 UDP 套接字。
func Dial(addr *net.UDPAddr, bufferSize int) (*Conn, error) {
	uc, err := net.DialUDP(networkFor(addr), nil, addr)
	if err != nil {
		return nil, err
	}
	return wrap(uc, bufferSize)
}

func networkFor(addr *net.UDPAddr) string {
	if addr != nil && addr.IP != nil && addr.IP.To4() != nil {
		return "udp4"
	}
	return "udp"
}

func wrap(uc *net.UDPConn, bufferSize int) (*Conn, error) {
	rc, err := uc.SyscallConn()
	if err != nil {
		uc.Close()
		return nil, err
	}
	c := &Conn{uc: uc, rc: rc}
	c.init(bufferSize)
	return c, nil
}

// IsClosed 判断错误是否由本地关闭套接字引起。
func IsClosed(err error) bool { return errors.Is(err, net.ErrClosed) }
