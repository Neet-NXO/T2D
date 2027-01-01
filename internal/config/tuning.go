package config

import (
	"time"

	"t2d/internal/sysmem"
)

// 性能关键参数全部固定内置，避免用户侧误配置导致吞吐/稳定性波动。
const (
	// UDPBuffer 是 UDP 套接字的内核缓冲。
	UDPBuffer = 16 << 20
	// Lanes 是每个方向的 TCP 连接数。小包与大块数据并存时，其中一条专供小包使用。
	Lanes = 5
	// FallbackLanes 是发送端无法使用 BBR、只能依赖 CUBIC 时的连接数：
	// CUBIC 单连接在有损链路上的吞吐与 1/sqrt(丢包率) 成正比，只能靠更多连接分摊丢包的影响。
	FallbackLanes = 16
	// MaxLanes 是客户端接受的 lane 数上限。
	MaxLanes = 16
	// DialTimeout 是单次 TCP 建连超时。
	DialTimeout = 10 * time.Second
	// FamilyFallback 是域名双栈解析时，首选地址族无响应后改试另一地址族的等待时间。
	FamilyFallback = 1500 * time.Millisecond
	// KeepAlive 是内核 TCP keepalive 间隔（应用层另有保活帧）。
	KeepAlive = 30 * time.Second
	// StatsInterval 是统计日志间隔。
	StatsInterval = 60 * time.Second
	// CleanupInterval 是会话过期检查间隔。
	CleanupInterval = 30 * time.Second
)

// TCPBuffer 返回每条 lane 的 TCP 内核缓冲上限（需要 CAP_NET_ADMIN；否则使用内核自动调优）。
//
// 单条 lane 的吞吐不会超过 缓冲/RTT：16MB 在 80ms 下只有 1.6Gbps。内存只在真正有在途或乱序数据时才占用。
func TCPBuffer() int { return sysmem.Scaled(128, 4<<20, 64<<20) }
