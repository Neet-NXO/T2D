package lane

import (
	"sync"
	"time"

	"t2d/internal/tcpopt"
	"t2d/internal/txq"
)

const (
	minStall = 15 * time.Millisecond
	maxStall = 200 * time.Millisecond
)

// stallGuard 保留最近一批已取走的数据报，直到确认它们离开了本机。
//
// 数据一旦写入某条 TCP 连接就无法撤回；如果这条连接随即停滞（BBR 进入 ProbeRTT、拥塞窗口骤降），
// 整个会话都要等它。此时把同一批数据交给其它 lane 再发一次，接收端会按序号去重。
type stallGuard struct {
	mu    sync.Mutex
	pkts  []txq.Packet
	busy  bool // 写调用尚未返回
	timer *time.Timer
	fire  func()
}

func (g *stallGuard) init(c *Conn, q *txq.Queue, slot *txq.Slot) {
	g.fire = func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if len(g.pkts) == 0 {
			return
		}
		if !g.busy {
			if info, ok := tcpopt.Query(c.rc); !ok || info.Unsent == 0 {
				g.release()
				return
			}
		}
		q.Reinject(slot, g.pkts)
		g.release()
	}
}

func (g *stallGuard) release() {
	txq.Release(g.pkts)
	g.pkts = g.pkts[:0]
}

// begin 在写入前登记一批数据报，接管其引用；expected 是预计发完所需的时间。
func (g *stallGuard) begin(pkts []txq.Packet, expected time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.release()
	g.pkts = append(g.pkts, pkts...)
	g.busy = true
	d := min(max(2*expected+minStall/2, minStall), maxStall)
	if g.timer == nil {
		g.timer = time.AfterFunc(d, g.fire)
	} else {
		g.timer.Reset(d)
	}
}

// written 标记写调用已返回。
func (g *stallGuard) written() {
	g.mu.Lock()
	g.busy = false
	g.mu.Unlock()
}

func (g *stallGuard) stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.timer != nil {
		g.timer.Stop()
	}
	g.release()
}
