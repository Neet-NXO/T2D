// Package sysmem 按机器内存决定缓冲上限。
//
// 万兆长肥管道（10Gbps × 80ms）单向就有 100MB 在途数据，需要很大的窗口；
// 同一套固定值放到 512MB 的路由器上则会耗尽内存。
package sysmem

import "sync"

const fallback = 2 << 30 // 无法获知时按 2GB 估计

// Total 返回物理内存字节数。
var Total = sync.OnceValue(func() uint64 {
	if t := total(); t > 0 {
		return t
	}
	return fallback
})

// Scaled 返回 Total/div，并限制在 [lo, hi] 之内。
func Scaled(div uint64, lo, hi int) int {
	return scale(Total(), div, lo, hi)
}

func scale(total, div uint64, lo, hi int) int {
	return int(min(max(total/div, uint64(lo)), uint64(hi)))
}
