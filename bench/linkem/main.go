//go:build linux

// linkem 是一个用户态链路仿真器：创建两块 TUN 网卡，在两者之间转发 IP 包，
// 并按方向施加限速、瓶颈队列、传播时延、抖动和丢包。
//
// 用它而不是 tc netem，是因为很多云主机/容器内核没有编译 sch_netem。
//
// 默认逐个处理 ≤MTU 的报文。万兆链路上每秒近百万个报文，逐包收发会先耗尽 CPU，
// 因此提供 -gso 模式：TUN 启用 TSO/USO，一次收发最大 64KB 的聚合包，
// 但丢包与瓶颈队列仍按其中每个段独立判定（见 split.go），语义与逐包模式一致。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type profile struct {
	RateBps  float64       // 0 = 不限速
	Delay    time.Duration // 单向传播时延
	Jitter   time.Duration // 附加随机时延（不产生乱序）
	Loss     float64       // 随机丢包率 0..1
	Burst    float64       // 平均连续丢包长度；>1 时使用 Gilbert-Elliott 模型
	QueueMs  float64       // 瓶颈队列深度（毫秒，按 RateBps 折算）
	OutageAt time.Duration // 断网开始时间（相对启动）
	OutageOf time.Duration // 断网时长
}

func parseProfile(s string) (profile, error) {
	p := profile{QueueMs: 100, Burst: 1}
	for _, kv := range strings.Split(s, ",") {
		if kv == "" {
			continue
		}
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return p, fmt.Errorf("bad item %q", kv)
		}
		var err error
		switch k {
		case "rate": // Mbps
			p.RateBps, err = strconv.ParseFloat(v, 64)
			p.RateBps *= 1e6
		case "delay":
			p.Delay, err = time.ParseDuration(v)
		case "jitter":
			p.Jitter, err = time.ParseDuration(v)
		case "loss": // 百分比
			p.Loss, err = strconv.ParseFloat(v, 64)
			p.Loss /= 100
		case "burst":
			p.Burst, err = strconv.ParseFloat(v, 64)
		case "queue":
			p.QueueMs, err = strconv.ParseFloat(v, 64)
		case "outage_at":
			p.OutageAt, err = time.ParseDuration(v)
		case "outage_for":
			p.OutageOf, err = time.ParseDuration(v)
		default:
			err = fmt.Errorf("unknown key %q", k)
		}
		if err != nil {
			return p, err
		}
	}
	return p, nil
}

type pkt struct {
	buf []byte
	n   int
	due int64
}

type counters struct {
	In, LossDrop, QueueDrop, Out, OutBytes, WriteErr atomic.Uint64
}

type direction struct {
	name     string
	src, dst int
	p        profile
	c        counters
	mu       sync.Mutex
	cond     *sync.Cond
	q        []pkt
	head     int
	free     [][]byte
	bad      bool
	gso      bool
	big      [][]byte // GSO 模式下 64KB 缓冲的空闲链表
	start    time.Time
}

func nowNs() int64 {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return ts.Nano()
}

func (d *direction) lost() bool {
	if d.p.OutageOf > 0 {
		e := time.Since(d.start)
		if e >= d.p.OutageAt && e < d.p.OutageAt+d.p.OutageOf {
			return true
		}
	}
	if d.p.Loss <= 0 {
		return false
	}
	if d.p.Burst <= 1 {
		return rand.Float64() < d.p.Loss
	}
	// Gilbert-Elliott：坏状态全丢，平均停留 Burst 个包，总体丢包率等于 Loss。
	exit := 1 / d.p.Burst
	enter := d.p.Loss * exit / (1 - d.p.Loss)
	if d.bad {
		if rand.Float64() < exit {
			d.bad = false
		}
	} else if rand.Float64() < enter {
		d.bad = true
	}
	return d.bad
}

func (d *direction) reader() {
	runtime.LockOSThread()
	if d.gso {
		d.readerGSO()
		return
	}
	var linkFree, lastDue int64
	buf := make([]byte, 2048)
	for {
		n, err := unix.Read(d.src, buf)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			if err == unix.EIO { // 网卡尚未 up
				time.Sleep(10 * time.Millisecond)
				continue
			}
			log.Printf("%s read: %v", d.name, err)
			return
		}
		d.c.In.Add(1)
		if d.lost() {
			d.c.LossDrop.Add(1)
			continue
		}
		now := nowNs()
		depart := now
		if d.p.RateBps > 0 {
			if linkFree < now {
				linkFree = now
			}
			if float64(linkFree-now) > d.p.QueueMs*1e6 {
				d.c.QueueDrop.Add(1)
				continue
			}
			linkFree += int64(float64(n*8) / d.p.RateBps * 1e9)
			depart = linkFree
		}
		due := depart + int64(d.p.Delay)
		if d.p.Jitter > 0 {
			due += rand.Int64N(int64(d.p.Jitter))
		}
		if due < lastDue {
			due = lastDue
		}
		lastDue = due

		d.mu.Lock()
		var b []byte
		if l := len(d.free); l > 0 {
			b = d.free[l-1]
			d.free = d.free[:l-1]
		} else {
			b = make([]byte, 2048)
		}
		d.q = append(d.q, pkt{buf: b, n: n, due: due})
		buf, d.q[len(d.q)-1].buf = b, buf
		d.mu.Unlock()
		d.cond.Signal()
	}
}

func (d *direction) writer() {
	runtime.LockOSThread()
	batch := make([]pkt, 0, 256)
	for {
		d.mu.Lock()
		for _, p := range batch {
			if cap(p.buf) > 4096 {
				d.big = append(d.big, p.buf)
			} else {
				d.free = append(d.free, p.buf)
			}
		}
		batch = batch[:0]
		for d.head == len(d.q) {
			d.q, d.head = d.q[:0], 0
			d.cond.Wait()
		}
		now := nowNs()
		wait := d.q[d.head].due - now
		if wait > 0 {
			d.mu.Unlock()
			ts := unix.NsecToTimespec(wait)
			_ = unix.Nanosleep(&ts, nil)
			continue
		}
		for d.head < len(d.q) && len(batch) < cap(batch) && d.q[d.head].due <= now {
			batch = append(batch, d.q[d.head])
			d.q[d.head].buf = nil
			d.head++
		}
		if d.head > 4096 && d.head*2 > len(d.q) {
			d.q = append(d.q[:0], d.q[d.head:]...)
			d.head = 0
		}
		d.mu.Unlock()
		for _, p := range batch {
			if _, err := unix.Write(d.dst, p.buf[:p.n]); err == nil {
				d.c.Out.Add(1)
				d.c.OutBytes.Add(uint64(p.n))
			} else {
				d.c.WriteErr.Add(1)
			}
		}
	}
}

func openTUN(name string, gso bool) (int, error) {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	ifr, err := unix.NewIfreq(name)
	if err != nil {
		return -1, err
	}
	flags := uint16(unix.IFF_TUN | unix.IFF_NO_PI)
	if gso {
		flags |= unix.IFF_VNET_HDR
	}
	ifr.SetUint16(flags)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
		return -1, fmt.Errorf("TUNSETIFF %s: %w", name, err)
	}
	if gso {
		const offloads = unix.TUN_F_CSUM | unix.TUN_F_TSO4 | unix.TUN_F_USO4 | unix.TUN_F_USO6
		if err := unix.IoctlSetInt(fd, unix.TUNSETOFFLOAD, offloads); err != nil {
			return -1, fmt.Errorf("TUNSETOFFLOAD %s: %w", name, err)
		}
	}
	return fd, nil
}

func main() {
	a := flag.String("a", "emu-a", "A 端 TUN 名称")
	b := flag.String("b", "emu-b", "B 端 TUN 名称")
	ab := flag.String("ab", "", "A→B 链路参数，如 rate=100,delay=40ms,loss=1,queue=100")
	ba := flag.String("ba", "", "B→A 链路参数")
	gso := flag.Bool("gso", false, "启用 TSO/USO 聚合收发，用于万兆链路（仅 IPv4）")
	flag.Parse()

	pab, err := parseProfile(*ab)
	if err != nil {
		log.Fatal(err)
	}
	pba, err := parseProfile(*ba)
	if err != nil {
		log.Fatal(err)
	}
	fa, err := openTUN(*a, *gso)
	if err != nil {
		log.Fatal(err)
	}
	fb, err := openTUN(*b, *gso)
	if err != nil {
		log.Fatal(err)
	}
	now := time.Now()
	dirs := []*direction{
		{name: "ab", src: fa, dst: fb, p: pab, start: now, gso: *gso},
		{name: "ba", src: fb, dst: fa, p: pba, start: now, gso: *gso},
	}
	for _, d := range dirs {
		d.cond = sync.NewCond(&d.mu)
		go d.reader()
		go d.writer()
	}
	fmt.Println("ready")

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	out := map[string]map[string]uint64{}
	for _, d := range dirs {
		out[d.name] = map[string]uint64{
			"in": d.c.In.Load(), "loss_drop": d.c.LossDrop.Load(), "queue_drop": d.c.QueueDrop.Load(),
			"out": d.c.Out.Load(), "out_bytes": d.c.OutBytes.Load(), "write_err": d.c.WriteErr.Load(),
		}
	}
	_ = json.NewEncoder(os.Stdout).Encode(out)
}
