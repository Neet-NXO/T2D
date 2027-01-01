//go:build linux

package tcpopt

import (
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const tcpRTOMaxMs = 44 // TCP_RTO_MAX_MS，x/sys 尚未导出

// Control 返回在 connect/listen 之前设置套接字的回调。
//
// 接收缓冲必须在握手前设置，窗口扩大因子才会按大缓冲协商。
// 只有持有 CAP_NET_ADMIN（*BUFFORCE 成功）时才固定缓冲；否则完全交给内核自动调优。
// 普通的 SO_RCVBUF 会被 net.core.rmem_max（多数发行版默认约 208KB）截断，
// 同时关闭自动调优，反而把单连接吞吐锁死在 208KB/RTT——旧版在公网上很慢的首要原因。
func Control(buffer int) func(network, address string, c syscall.RawConn) error {
	return func(_, _ string, c syscall.RawConn) error {
		return c.Control(func(fd uintptr) {
			s := int(fd)
			_ = unix.SetsockoptInt(s, unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, buffer)
			_ = unix.SetsockoptInt(s, unix.SOL_SOCKET, unix.SO_SNDBUFFORCE, buffer)
			setTCP(s)
		})
	}
}

func setTCP(s int) {
	_ = unix.SetsockoptString(s, unix.IPPROTO_TCP, unix.TCP_CONGESTION, preferredCC)
	_ = unix.SetsockoptInt(s, unix.IPPROTO_TCP, unix.TCP_NODELAY, 1)
	_ = unix.SetsockoptInt(s, unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(userTimeout/time.Millisecond))
	_ = unix.SetsockoptInt(s, unix.IPPROTO_TCP, unix.TCP_THIN_LINEAR_TIMEOUTS, 1)
	_ = unix.SetsockoptInt(s, unix.IPPROTO_TCP, tcpRTOMaxMs, int(rtoMax/time.Millisecond))
}

// Apply 对已建立的连接再次设置 TCP 选项，不依赖从监听套接字继承。
func Apply(c syscall.Conn) {
	if rc, err := c.SyscallConn(); err == nil {
		_ = rc.Control(func(fd uintptr) { setTCP(int(fd)) })
	}
}

// Congestion 返回连接实际使用的拥塞控制算法名。
func Congestion(c syscall.RawConn) string {
	name := ""
	_ = c.Control(func(fd uintptr) {
		name, _ = unix.GetsockoptString(int(fd), unix.IPPROTO_TCP, unix.TCP_CONGESTION)
	})
	return strings.TrimRight(name, "\x00")
}

// LossTolerant 报告本机能否为外层连接启用 BBR。
var LossTolerant = sync.OnceValue(func() bool {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	return unix.SetsockoptString(fd, unix.IPPROTO_TCP, unix.TCP_CONGESTION, preferredCC) == nil
})

// SetUnsentLimit 限制内核中“已写入但尚未发出”的数据量，使排队发生在可控的用户态队列中。
func SetUnsentLimit(c syscall.RawConn, bytes int) {
	_ = c.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, bytes)
	})
}

// SetReceiveBuffer 设置接收缓冲，返回是否有权限突破 net.core.rmem_max。
func SetReceiveBuffer(c syscall.RawConn, bytes int) bool {
	ok := false
	_ = c.Control(func(fd uintptr) {
		ok = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, bytes) == nil
		// 手动设置缓冲不会更新内核的 window_clamp；它一旦在小缓冲时被压低，窗口就再也涨不上去。
		// 放开它，让窗口只受缓冲大小约束。
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_WINDOW_CLAMP, 1<<30)
	})
	return ok
}

// Unread 返回已按序到达、但应用尚未读取的字节数。
func Unread(c syscall.RawConn) int {
	n := 0
	_ = c.Control(func(fd uintptr) { n, _ = unix.IoctlGetInt(int(fd), unix.SIOCINQ) })
	return n
}

// SetPacing 限制连接的最大发送速率（字节/秒），0 表示不限制。
func SetPacing(c syscall.RawConn, rate uint64) {
	v := -1
	if rate > 0 && rate < 1<<31-1 {
		v = int(rate)
	}
	_ = c.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MAX_PACING_RATE, v)
	})
}

// Query 读取 TCP_INFO。
func Query(c syscall.RawConn) (Info, bool) {
	var ti *unix.TCPInfo
	var err error
	if cerr := c.Control(func(fd uintptr) {
		ti, err = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
	}); cerr != nil || err != nil {
		return Info{}, false
	}
	in := Info{
		RTT:          time.Duration(ti.Rtt) * time.Microsecond,
		PacingRate:   ti.Pacing_rate,
		DeliveryRate: ti.Delivery_rate,
		MinRTT:       time.Duration(ti.Min_rtt) * time.Microsecond,
		Delivered:    uint64(ti.Delivered),
		Retrans:      uint64(ti.Total_retrans),
		Segments:     uint64(ti.Data_segs_out),
		Sent:         ti.Bytes_sent,
		MSS:          int(ti.Snd_mss),
		Unsent:       int(ti.Notsent_bytes),
	}
	inflight := int(ti.Unacked) - int(ti.Sacked) - int(ti.Lost) + int(ti.Retrans)
	in.Room = (int(ti.Snd_cwnd)-inflight)*in.MSS - in.Unsent
	if in.PacingRate == ^uint64(0) {
		in.PacingRate = 0
	}
	return in, true
}

// InStartup 报告使用 BBR 的连接是否仍处于 STARTUP 阶段。
func InStartup(c syscall.RawConn) bool {
	startup := false
	_ = c.Control(func(fd uintptr) {
		// pacing_gain 以 256 为 1；只有 STARTUP 会超过 2（约 2.89），其余阶段最高 1.25。收到首个 ACK 之前为 0。
		if in, err := unix.GetsockoptTCPCCBBRInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_CC_INFO); err == nil {
			startup = in.Pacing_gain == 0 || in.Pacing_gain > 2<<8
		}
	})
	return startup
}

// CanAlign 报告本平台能否保证写入从新的 TCP 段开始。
const CanAlign = true

// WriteAligned 发送 b，并保证其后的写入从新的 TCP 段开始（MSG_EOR）。
func WriteAligned(c syscall.RawConn, b []byte) (int, error) {
	sent := 0
	var serr error
	err := c.Write(func(fd uintptr) bool {
		for sent < len(b) {
			n, e := unix.SendmsgN(int(fd), b[sent:], nil, nil, unix.MSG_EOR|unix.MSG_DONTWAIT|unix.MSG_NOSIGNAL)
			switch e {
			case nil:
				sent += n
			case unix.EINTR:
			case unix.EAGAIN:
				return false
			default:
				serr = os.NewSyscallError("sendmsg", e)
				return true
			}
		}
		return true
	})
	if err != nil {
		return sent, err
	}
	return sent, serr
}

// WaitWritable 阻塞到套接字可写（未发送数据低于 SetUnsentLimit 的阈值）。
//
// 在回调里主动 poll 一次有两个作用：避免无谓等待；当不可写时让内核置位 SOCK_NOSPACE，
// 这样缓冲腾出后才一定会产生边沿触发事件。
func WaitWritable(c syscall.RawConn) error {
	var perr error
	err := c.Write(func(fd uintptr) bool {
		p := [1]unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
		for {
			n, e := unix.Poll(p[:], 0)
			if e == unix.EINTR {
				continue
			}
			if e != nil {
				perr = os.NewSyscallError("poll", e)
				return true
			}
			if n == 0 {
				return false
			}
			if p[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
				perr = net.ErrClosed
			}
			return true
		}
	})
	if err != nil {
		return err
	}
	return perr
}
