// Package stats 维护进程级流量计数。
package stats

import (
	"sync/atomic"
	"time"
)

// Stats 统计信息（UDP 侧口径）。计数按批累加，不在每个包上做原子操作。
type Stats struct {
	BytesSent       atomic.Uint64
	BytesReceived   atomic.Uint64
	PacketsSent     atomic.Uint64
	PacketsReceived atomic.Uint64
	Errors          atomic.Uint64
	ActiveSessions  atomic.Int32
	start           time.Time
}

// New 创建新的统计实例
func New() *Stats { return &Stats{start: time.Now()} }

// Received 累加收到的数据报。
func (s *Stats) Received(packets, bytes int) {
	s.PacketsReceived.Add(uint64(packets))
	s.BytesReceived.Add(uint64(bytes))
}

// Sent 累加发出的数据报。
func (s *Stats) Sent(packets, bytes int) {
	s.PacketsSent.Add(uint64(packets))
	s.BytesSent.Add(uint64(bytes))
}

// Uptime 获取运行时间
func (s *Stats) Uptime() time.Duration { return time.Since(s.start).Round(time.Second) }
