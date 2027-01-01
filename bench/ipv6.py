#!/usr/bin/env python3
"""IPv4 / IPv6 / 上下行混合地址族的有损链路对照（需要 root）。

与 run.py 不同，这里使用内核自带的 sch_netem 和内核态 WireGuard，因此要求内核启用 IPv6、netem、wireguard、veth；
主流发行版的默认内核都满足。另需 iproute2、ethtool、iperf3、wireguard-tools。

用法： bench/ipv6.py --t2d build/T2D --udpbench build/bench/udpbench
"""
import argparse, json, os, subprocess, tempfile, time

C, S = "t2d6c", "t2d6s"
LINK = {4: ("10.71.0.1", "10.71.0.2"), 6: ("2001:db8:71::1", "2001:db8:71::2")}
LOOP = {4: "127.0.0.1", 6: "::1"}


def sh(cmd, check=True):
    r = subprocess.run(cmd, shell=True, capture_output=True, text=True)
    if check and r.returncode:
        raise RuntimeError(f"{cmd}: {r.stderr.strip()} {r.stdout[-300:]}")
    return r.stdout


def host(a):
    return f"[{a}]" if ":" in a else a


class Env:
    def __init__(self, t2d, up, down, local, loss, rate, drop_raw=False):
        self.dir, self.procs, self.local = tempfile.mkdtemp(prefix="t2d6-"), [], LOOP[local]
        self.clean()
        for n in (C, S):
            sh(f"ip netns add {n}; ip -n {n} link set lo up")
        sh(f"ip link add v0 netns {C} type veth peer name v1 netns {S}")
        for i, (n, d) in enumerate(((C, "v0"), (S, "v1"))):
            sh(f"ip netns exec {n} ethtool -K {d} tso off gso off gro off")  # 让 netem 按单个报文丢包
            sh(f"ip -n {n} addr add {LINK[4][i]}/24 dev {d}; ip -n {n} addr add {LINK[6][i]}/64 dev {d} nodad; ip -n {n} link set {d} mtu 1500 up")
            sh(f"ip netns exec {n} tc qdisc add dev {d} root netem delay 20ms loss {loss}% rate {rate}mbit limit 2000")
        time.sleep(0.5)
        self.direct = LINK[up][1]
        if t2d:
            crypto = {"type": "aes-128-gcm", "password": "bench"}
            common = {"buffer_size": 4194304, "upstream_crypto": crypto, "downstream_crypto": crypto}
            u, d, lo = host(LINK[up][1]), host(LINK[down][1]), host(self.local)
            cfg = {S: {"mode": "server", "upstream_port": f"{u}:9001", "downstream_port": f"{d}:9002", "backend_addr": f"{lo}:51820", "max_packet_size": 65536, **common},
                   C: {"mode": "client", "listen_addr": f"{lo}:51820", "server_upstream": f"{u}:9001", "server_downstream": f"{d}:9002", "max_packet_size": 1500, **common}}
            wrap = "setpriv --bounding-set=-net_raw --inh-caps=-net_raw" if drop_raw else ""
            for n in (S, C):
                json.dump(cfg[n], open(f"{self.dir}/{n}.json", "w"))
                self.spawn(n, f"{wrap} {t2d} -config {self.dir}/{n}.json")
                time.sleep(0.7)
            time.sleep(1.5)
        self.t2d = t2d

    def spawn(self, ns, cmd):
        self.procs.append(subprocess.Popen(f"exec ip netns exec {ns} {cmd}", shell=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL))

    def tcp(self, cc, inner6, dur):
        keys = [sh("wg genkey").strip() for _ in range(2)]
        pub = [subprocess.run(["wg", "pubkey"], input=k, capture_output=True, text=True).stdout.strip() for k in keys]
        for i, n in enumerate((C, S)):
            open(f"{self.dir}/k{i}", "w").write(keys[i])
            ep = f"endpoint {host(self.local if self.t2d else self.direct)}:51820" if i == 0 else ""
            sh(f"ip -n {n} link add wg0 type wireguard")
            sh(f"ip netns exec {n} wg set wg0 private-key {self.dir}/k{i} {'listen-port 51820' if i else ''} peer {pub[1 - i]} allowed-ips 0.0.0.0/0,::/0 {ep}")
            sh(f"ip -n {n} addr add 10.72.0.{i + 1}/24 dev wg0; ip -n {n} addr add fd72::{i + 1}/64 dev wg0 nodad; ip -n {n} link set wg0 mtu 1420 up")
        dst = "fd72::2" if inner6 else "10.72.0.2"
        self.spawn(S, f"iperf3 -s -B {dst}")
        time.sleep(0.6)
        j = json.loads(sh(f"ip netns exec {C} timeout {dur + 25} iperf3 -c {dst} -C {cc} -t {dur} -O 3 -R -J --connect-timeout 8000 2>/dev/null"))
        return f"{j['end']['sum_received']['bits_per_second'] / 1e6:.1f} Mbps"

    def udp(self, bench, mbps, dur):
        addr = f"'{host(self.local)}:51820'"
        self.spawn(S, f"{bench} server -listen {addr}")
        time.sleep(0.5)
        r = json.loads(sh(f"ip netns exec {C} timeout {dur + 30} {bench} client -to {addr} -dir down -size 1200 -mbps {mbps} -dur {dur}s"))
        return f"业务丢包 {r['loss_pct']:.2f}%，单向时延 p50 {r['lat_p50_ms']:.0f} / p95 {r['lat_p95_ms']:.0f} / p99 {r['lat_p99_ms']:.0f} ms"

    def clean(self):
        for n in (C, S):
            sh(f"ip netns del {n}", check=False)

    def __enter__(self):
        return self

    def __exit__(self, *_):
        for p in self.procs:
            p.terminate()
        time.sleep(0.3)
        self.clean()


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--t2d", default="build/T2D")
    ap.add_argument("--udpbench", default="build/bench/udpbench")
    ap.add_argument("--part", choices=("tcp", "udp", "all"), default="all")
    a = ap.parse_args()
    t2d, bench = os.path.abspath(a.t2d), os.path.abspath(a.udpbench)
    for m in ("tcp_bbr", "wireguard", "sch_netem", "veth"):
        sh(f"modprobe {m}", check=False)
    if a.part != "udp":
        print("隧道内 TCP（CUBIC），链路 40Mbps、RTT 40ms、丢包 1%")
        for name, b, up, down, local, inner6 in (
                ("WireGuard 直连 IPv4", None, 4, 4, 4, False), ("WireGuard 直连 IPv6", None, 6, 6, 6, False),
                ("T2D 全 IPv4", t2d, 4, 4, 4, False), ("T2D 全 IPv6", t2d, 6, 6, 6, False),
                ("T2D 上行 IPv4 / 下行 IPv6", t2d, 4, 6, 4, False), ("T2D 上行 IPv6 / 下行 IPv4，内层 IPv6", t2d, 6, 4, 6, True)):
            with Env(b, up, down, local, 1, 40) as e:
                print(f"  {name}: {e.tcp('cubic', inner6, 8)}", flush=True)
    if a.part != "tcp":
        print("3Mbps 恒速 UDP，RTT 40ms、丢包 3%（物理单向时延 20ms）")
        for fam in (4, 6):
            for raw in (True, False):
                with Env(t2d, fam, fam, fam, 3, 40, drop_raw=not raw) as e:
                    print(f"  IPv{fam}{'' if raw else '，无 CAP_NET_RAW'}: {e.udp(bench, 3, 12)}", flush=True)


if __name__ == "__main__":
    main()
