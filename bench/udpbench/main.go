//go:build linux

// udpbench 是用于 T2D 压测的 UDP 负载发生器。
//
//	udpbench server -listen :51820
//	udpbench client -to 127.0.0.1:51820 -dir up|down|echo -size 1420 -mbps 0 -dur 10s
//
// up/down 测单向吞吐、丢包、乱序与单向时延；echo 测往返时延分布（模拟游戏/语音小包）。
// 单向时延依赖两端共享 CLOCK_MONOTONIC，因此只在同一台机器（可跨 netns）内有意义。
package main

import (
	"encoding/binary"
	"encoding/json"
	"flag"
	"log"
	"math"
	"net"
	"net/netip"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"t2d/internal/udpio"
)

const (
	kindData   = 1
	kindStart  = 2
	kindStatRq = 3
	kindStat   = 4
	kindEcho   = 5
	kindDone   = 6

	minSize = 40
	sockBuf = 16 << 20
)

// 包布局：前 4 字节 04 00 00 00（与 WireGuard 数据包一致，便于走与真实业务相同的路径），
// 随后 kind(1) flow(1) 保留(2) seq(8) ts(8) arg1(8) arg2(8)。
func put(b []byte, kind, flow byte, seq uint64, ts int64) {
	b[0], b[1], b[2], b[3] = 4, 0, 0, 0
	b[4], b[5], b[6], b[7] = kind, flow, 0, 0
	binary.BigEndian.PutUint64(b[8:], seq)
	binary.BigEndian.PutUint64(b[16:], uint64(ts))
}

func nowNs() int64 {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return ts.Nano()
}

type receiver struct {
	Packets, Bytes, Reordered, Dup uint64
	MaxSeq                         uint64
	first, last                    int64
	lat                            []int64
	perSec                         []uint64
}

func (r *receiver) add(p []byte, now int64) {
	seq := binary.BigEndian.Uint64(p[8:])
	if r.first == 0 {
		r.first = now
	}
	r.last = now
	r.Packets++
	r.Bytes += uint64(len(p))
	sec := int((now - r.first) / 1e9)
	for len(r.perSec) <= sec {
		r.perSec = append(r.perSec, 0)
	}
	r.perSec[sec] += uint64(len(p))
	if seq > r.MaxSeq {
		r.MaxSeq = seq
	} else {
		r.Reordered++
	}
	if r.Packets%16 == 1 {
		r.lat = append(r.lat, now-int64(binary.BigEndian.Uint64(p[16:])))
	}
}

type result struct {
	Dir       string  `json:"dir"`
	Sent      uint64  `json:"sent"`
	Received  uint64  `json:"received"`
	LossPct   float64 `json:"loss_pct"`
	Reordered uint64  `json:"reordered"`
	Mbps      float64 `json:"mbps"`
	Kpps      float64 `json:"kpps"`
	LatP50    float64 `json:"lat_p50_ms"`
	LatP95    float64 `json:"lat_p95_ms"`
	LatP99    float64 `json:"lat_p99_ms"`
	LatMax    float64 `json:"lat_max_ms"`
	// Series 是每秒吞吐（Mbps）；Steady 是去掉前 2 秒起步阶段后的平均值。
	Series []int   `json:"series,omitempty"`
	Steady float64 `json:"steady_mbps"`
}

func pct(v []int64, q float64) float64 {
	if len(v) == 0 {
		return math.NaN()
	}
	return float64(v[min(len(v)-1, int(float64(len(v))*q))]) / 1e6
}

func fill(res *result, lat []int64) {
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	if len(lat) > 0 {
		res.LatP50, res.LatP95, res.LatP99, res.LatMax = pct(lat, .50), pct(lat, .95), pct(lat, .99), pct(lat, 1)
	}
}

func (r *receiver) result(dir string, sent uint64) result {
	res := result{Dir: dir, Sent: sent, Received: r.Packets, Reordered: r.Reordered}
	if sent > 0 {
		res.LossPct = 100 * (1 - float64(r.Packets)/float64(sent))
	}
	if d := float64(r.last - r.first); d > 0 {
		res.Mbps = float64(r.Bytes*8) / d * 1e3
		res.Kpps = float64(r.Packets) / d * 1e6
	}
	fill(&res, r.lat)
	n, sum := 0, 0
	for i, b := range r.perSec {
		mbps := int(b * 8 / 1e6)
		res.Series = append(res.Series, mbps)
		if i >= 2 && i < len(r.perSec)-1 { // 最后一秒通常不完整
			sum += mbps
			n++
		}
	}
	if res.Steady = res.Mbps; n > 0 {
		res.Steady = float64(sum) / float64(n)
	}
	return res
}

// flood 以给定速率（Mbps，0 为不限速）发送 dur，返回发送包数。
func flood(c *udpio.Conn, to netip.AddrPort, size int, mbps float64, dur time.Duration, stop *atomic.Bool) uint64 {
	const batch = 32
	tx := c.NewTx()
	mem := make([]byte, batch*size)
	pkts := make([][]byte, batch)
	for i := range pkts {
		pkts[i] = mem[i*size : (i+1)*size]
	}
	var seq uint64
	start := nowNs()
	end := start + int64(dur)
	n := batch
	if mbps > 0 { // 低速时减小突发
		n = max(1, min(batch, int(mbps*1e6/8/float64(size)/2000)))
	}
	for {
		now := nowNs()
		if now >= end || (stop != nil && stop.Load()) {
			return seq
		}
		if mbps > 0 {
			due := start + int64(float64(seq)*float64(size)*8/mbps*1e3)
			if wait := due - now; wait > 0 {
				ts := unix.NsecToTimespec(wait)
				_ = unix.Nanosleep(&ts, nil)
				now = nowNs()
			}
		}
		for i := 0; i < n; i++ {
			seq++
			put(pkts[i], kindData, 0, seq, now)
		}
		if _, err := tx.Send(pkts[:n], to, udpio.Local{}); err != nil && udpio.IsClosed(err) {
			return seq
		}
	}
}

func server(args []string) {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	listen := fs.String("listen", ":51820", "监听地址")
	_ = fs.Parse(args)
	ua, err := net.ResolveUDPAddr("udp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	c, err := udpio.Listen(ua, sockBuf)
	if err != nil {
		log.Fatal(err)
	}
	c.UDPConn()
	rx, tx := c.NewRx(), c.NewTx()
	var txMu sync.Mutex
	var replyFrom udpio.Local
	reply := func(b []byte, to netip.AddrPort) {
		txMu.Lock()
		_, _ = tx.Send([][]byte{b}, to, replyFrom)
		txMu.Unlock()
	}
	r := &receiver{}
	var lastStart uint64
	for {
		_, err := rx.Read(func(m *udpio.Packet) {
			p, from := m.Data, m.From
			replyFrom = m.Local
			if len(p) < minSize {
				return
			}
			switch p[4] {
			case kindData:
				r.add(p, nowNs())
			case kindEcho:
				reply(p, from)
			case kindStart:
				id := binary.BigEndian.Uint64(p[8:])
				reply(p[:minSize], from) // 确认
				if id == lastStart {
					return
				}
				lastStart = id
				r = &receiver{}
				if p[5] == 1 { // down
					size := int(binary.BigEndian.Uint32(p[24:]))
					mbps := math.Float64frombits(binary.BigEndian.Uint64(p[32:]))
					dur := time.Duration(binary.BigEndian.Uint32(p[28:])) * time.Millisecond
					go func() {
						sent := flood(c, from, size, mbps, dur, nil)
						b := make([]byte, minSize)
						for i := 0; i < 30; i++ {
							put(b, kindDone, 0, sent, 0)
							reply(b, from)
							time.Sleep(100 * time.Millisecond)
						}
					}()
				}
			case kindStatRq:
				js, _ := json.Marshal(r.result("up", binary.BigEndian.Uint64(p[8:])))
				b := make([]byte, minSize+len(js))
				put(b, kindStat, 0, 0, 0)
				copy(b[minSize:], js)
				reply(b, from)
			}
		})
		if err != nil && udpio.IsClosed(err) {
			return
		}
	}
}

func client(args []string) {
	fs := flag.NewFlagSet("client", flag.ExitOnError)
	to := fs.String("to", "127.0.0.1:51820", "目标地址")
	dir := fs.String("dir", "up", "up | down | echo")
	size := fs.Int("size", 1420, "数据报大小")
	mbps := fs.Float64("mbps", 0, "发送速率 Mbps，0 为不限速")
	pps := fs.Float64("pps", 100, "echo 模式的发包频率")
	dur := fs.Duration("dur", 10*time.Second, "时长")
	_ = fs.Parse(args)
	*size = max(*size, minSize)

	ua, err := net.ResolveUDPAddr("udp", *to)
	if err != nil {
		log.Fatal(err)
	}
	c, err := udpio.Dial(ua, sockBuf)
	if err != nil {
		log.Fatal(err)
	}
	if *dir == "echo" {
		echo(c, *size, *pps, *dur)
		return
	}

	started := make(chan struct{}, 1)
	doneSent := make(chan uint64, 1)
	stat := make(chan []byte, 1)
	r := &receiver{}
	var mu sync.Mutex
	go func() {
		rx := c.NewRx()
		for {
			_, err := rx.Read(func(m *udpio.Packet) {
				p := m.Data
				if len(p) < minSize {
					return
				}
				switch p[4] {
				case kindData:
					mu.Lock()
					r.add(p, nowNs())
					mu.Unlock()
				case kindStart:
					select {
					case started <- struct{}{}:
					default:
					}
				case kindDone:
					select {
					case doneSent <- binary.BigEndian.Uint64(p[8:]):
					default:
					}
				case kindStat:
					select {
					case stat <- append([]byte(nil), p[minSize:]...):
					default:
					}
				}
			})
			if err != nil && udpio.IsClosed(err) {
				return
			}
		}
	}()

	b := make([]byte, minSize)
	d := byte(0)
	if *dir == "down" {
		d = 1
	}
	put(b, kindStart, d, uint64(nowNs()), 0)
	binary.BigEndian.PutUint32(b[24:], uint32(*size))
	binary.BigEndian.PutUint32(b[28:], uint32(dur.Milliseconds()))
	binary.BigEndian.PutUint64(b[32:], math.Float64bits(*mbps))
	ctl := c.NewTx()
	ok := false
	for i := 0; i < 100 && !ok; i++ {
		_, _ = ctl.Send([][]byte{b}, netip.AddrPort{}, udpio.Local{})
		select {
		case <-started:
			ok = true
		case <-time.After(300 * time.Millisecond):
		}
	}
	if !ok {
		log.Fatal("server not reachable")
	}

	enc := json.NewEncoder(os.Stdout)
	if *dir == "down" {
		select {
		case sent := <-doneSent:
			time.Sleep(200 * time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			_ = enc.Encode(r.result("down", sent))
		case <-time.After(*dur + 20*time.Second):
			mu.Lock()
			defer mu.Unlock()
			_ = enc.Encode(r.result("down", 0))
		}
		return
	}
	sent := flood(c, netip.AddrPort{}, *size, *mbps, *dur, nil)
	time.Sleep(1500 * time.Millisecond)
	put(b, kindStatRq, 0, sent, 0)
	for i := 0; i < 100; i++ {
		_, _ = ctl.Send([][]byte{b}, netip.AddrPort{}, udpio.Local{})
		select {
		case js := <-stat:
			os.Stdout.Write(append(js, '\n'))
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
	log.Fatal("no stats from server")
}

func echo(c *udpio.Conn, size int, pps float64, dur time.Duration) {
	var mu sync.Mutex
	seen := map[uint64]int64{}
	go func() {
		rx := c.NewRx()
		for {
			_, err := rx.Read(func(m *udpio.Packet) {
				p := m.Data
				if len(p) < minSize || p[4] != kindEcho {
					return
				}
				seq := binary.BigEndian.Uint64(p[8:])
				rtt := nowNs() - int64(binary.BigEndian.Uint64(p[16:]))
				mu.Lock()
				if _, dup := seen[seq]; !dup {
					seen[seq] = rtt
				}
				mu.Unlock()
			})
			if err != nil && udpio.IsClosed(err) {
				return
			}
		}
	}()
	tx := c.NewTx()
	b := make([]byte, size)
	// 预热：建立会话
	for i := 0; i < 5; i++ {
		put(b, kindEcho, 0, uint64(1<<60)+uint64(i), nowNs())
		_, _ = tx.Send([][]byte{b}, netip.AddrPort{}, udpio.Local{})
		time.Sleep(200 * time.Millisecond)
	}
	start := nowNs()
	interval := int64(1e9 / pps)
	n := uint64(int64(dur) / interval)
	for seq := uint64(1); seq <= n; seq++ {
		due := start + int64(seq)*interval
		if w := due - nowNs(); w > 0 {
			ts := unix.NsecToTimespec(w)
			_ = unix.Nanosleep(&ts, nil)
		}
		put(b, kindEcho, 0, seq, nowNs())
		_, _ = tx.Send([][]byte{b}, netip.AddrPort{}, udpio.Local{})
	}
	time.Sleep(2 * time.Second)
	mu.Lock()
	defer mu.Unlock()
	res := result{Dir: "echo", Sent: n}
	var lat []int64
	for seq, rtt := range seen {
		if seq < 1<<60 {
			lat = append(lat, rtt)
		}
	}
	res.Received = uint64(len(lat))
	res.LossPct = 100 * (1 - float64(res.Received)/float64(n))
	fill(&res, lat)
	_ = json.NewEncoder(os.Stdout).Encode(res)
}

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: udpbench server|client [flags]")
	}
	switch os.Args[1] {
	case "server":
		server(os.Args[2:])
	case "client":
		client(os.Args[2:])
	default:
		log.Fatal("unknown mode")
	}
}
