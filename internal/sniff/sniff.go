// Package sniff 旁路读取 TCP 连接的入站段。
//
// 内核只会按序把 TCP 数据交给应用：一个段丢失后，它后面已经到达本机的数据都会被扣在乱序队列里，
// 直到重传补齐（约 1 个 RTT）。这就是 TCP-in-TCP 队头阻塞的根源。
// 本包用 AF_PACKET 直接拿到这些已经到达的段，让上层在有冗余编码的情况下立即恢复数据。
// 连接本身仍是由内核完整维护的真实 TCP：握手、确认、重传、拥塞控制都不受影响。
//
// 同一方向的所有连接共用一组套接字，避免每条连接各自为每个包唤醒一次。
//
// 需要 CAP_NET_RAW；没有权限时 Supported 返回 false，上层退回普通按序读取。
package sniff

import "net/netip"

// Flow 描述要旁路读取的连接：只捕获 Remote -> Local 方向。
type Flow struct {
	Remote netip.AddrPort
	Local  netip.AddrPort
	// Accepted 表示这是监听端接受的连接：同组连接共享本地端口；否则同组连接共享远端地址。
	Accepted bool
}

// Handler 处理旁路读到的数据。实现必须可比较（通常为指针），并且必须可并发调用：
// 一条连接绝大多数时候由同一个协程处理，但读取协程增加、或 TCP 超时重传后重算流哈希时，会迁移到另一个协程。
type Handler interface {
	// Segment 处理一段连续的 TCP 载荷（可能是 GRO 聚合后的多个段），仅在调用期间有效。
	Segment(payload []byte)
	// Flush 在一批数据处理完后调用。
	Flush()
}

// group 是共用一个套接字的连接组。
type group struct {
	addr  netip.Addr // 主动连接：远端地址；监听端：未指定，仅区分地址族
	port  uint16
	local bool
	v6    bool
}

func (f Flow) group() group {
	g := group{v6: !f.Remote.Addr().Is4()}
	if f.Accepted {
		g.local, g.port = true, f.Local.Port()
	} else {
		g.addr, g.port = f.Remote.Addr(), f.Remote.Port()
	}
	return g
}

// key 在组内唯一标识一条连接。
type key struct {
	remote netip.AddrPort
	local  uint16
}

func (f Flow) key() key { return key{f.Remote, f.Local.Port()} }
