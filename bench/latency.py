#!/usr/bin/env python3
"""不同负载下 T2D 给小包增加的时延（需要 root 与 /dev/net/tun）。

在同一条仿真链路上依次施加负载，同时测量隧道内 120 字节小包的往返时延，再减去链路的物理往返时延。
不指定 --t2d 时测量裸 WireGuard，作为对照。

用法： bench/latency.py --t2d build/T2D [--rate 100] [--delay 40ms] [--loss 0]
"""
import argparse, json, os, subprocess, time

import run

LOADS = (("空载", None), ("UDP 30%", 0.3), ("UDP 60%", 0.6), ("UDP 85%", 0.85), ("TCP CUBIC 跑满", "cubic"), ("TCP BBR 跑满", "bbr"))


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--t2d")
    ap.add_argument("--bin", default=os.path.join(run.ROOT, "build", "bench"))
    ap.add_argument("--rate", type=int, default=100, help="链路带宽 Mbps")
    ap.add_argument("--delay", default="40ms", help="单向时延")
    ap.add_argument("--loss", type=float, default=0, help="丢包百分比")
    ap.add_argument("--dur", type=int, default=6)
    a = ap.parse_args()
    base = 2 * float(a.delay.removesuffix("ms"))
    print(f"链路 {a.rate}Mbps，物理往返 {base:g}ms，丢包 {a.loss:g}%，{'T2D' if a.t2d else '裸 WireGuard'}；以下为超出物理往返的部分")
    with run.Env(a.bin, dict(rate=a.rate, delay=a.delay, loss=a.loss)) as e:
        if a.t2d:
            e.start_t2d(os.path.abspath(a.t2d), "aes-128-gcm")
        e.start_wg("127.0.0.1:51820" if a.t2d else f"{run.B}:51820")
        e.iperf_server(run.WB)
        time.sleep(0.5)
        ns = ["ip", "netns", "exec", run.CLI]
        for name, load in LOADS:
            bg = None
            if load:
                kind = ["-C", load] if isinstance(load, str) else ["-u", "-l", "1300", "-b", f"{a.rate * load:g}M"]
                bg = subprocess.Popen(ns + ["iperf3", "-c", run.WB, "-R", "-J", "-t", str(a.dur + 2)] + kind, stdout=subprocess.PIPE, text=True)
                time.sleep(1)  # 跳过起步阶段
            r = json.loads(run.sh(ns + [f"{a.bin}/udpbench", "client", "-to", f"{run.WB}:7000", "-dir", "echo", "-size", "120", "-pps", "100", "-dur", f"{a.dur}s"], timeout=60))
            mbps = ""
            if bg:
                end = json.loads(bg.communicate(timeout=60)[0])["end"]
                mbps = f"{(end.get('sum_received') or end['sum'])['bits_per_second'] / 1e6:.0f} Mbps"
            print(f"  {name:16s} {mbps:9s} p50 {r['lat_p50_ms'] - base:+6.1f}  p95 {r['lat_p95_ms'] - base:+6.1f}  p99 {r['lat_p99_ms'] - base:+6.1f} ms", flush=True)
            time.sleep(1.5)


if __name__ == "__main__":
    main()
