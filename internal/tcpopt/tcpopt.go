// Package tcpopt 集中管理外层 TCP 套接字的内核参数。
package tcpopt

import "time"

// Info 是调度所需的 TCP 状态子集。
type Info struct {
	RTT          time.Duration
	MinRTT       time.Duration
	PacingRate   uint64 // 字节/秒，0 表示未知
	DeliveryRate uint64 // 字节/秒
	Delivered    uint64 // 累计送达段数（含 SACK，不受丢包空洞影响）
	Retrans      uint64 // 累计重传段数
	Segments     uint64 // 累计发送数据段数
	Sent         uint64 // 累计发送数据字节数，内核不支持时为 0
	MSS          int    // 每段载荷字节数
	Unsent       int    // 已写入内核但尚未发出的字节数
	Startup      bool   // BBR 仍在指数增长、尚未探明带宽；仅由 InStartup 填充
	Room         int    // 拥塞窗口剩余空间（字节，已扣除内核中未发送的数据）；可能为负
}

const (
	// userTimeout：数据发出后超过该时间仍未被确认即判定连接已死，由上层重连。
	userTimeout = 15 * time.Second
	// rtoMax 限制外层 RTO 的指数退避（Linux 6.15+）。默认上限 120s，
	// 链路短暂中断恢复后连接可能仍要空等很久，这是 TCP-in-TCP 长时间“假死”的主因之一。
	rtoMax = time.Second
	// preferredCC 是外层首选拥塞控制：不把随机丢包当作拥塞信号。
	preferredCC = "bbr"
)
