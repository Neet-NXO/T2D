#!/usr/bin/env python3
"""T2D 端到端压测编排（需要 root 与 /dev/net/tun）。

拓扑（两个 netns，互不影响宿主网络）：

  [t2dcli] iperf3/udpbench -> (WireGuard) -> T2D client ==TCP==> 链路 ==TCP==> T2D server -> (WireGuard) -> iperf3/udpbench [t2dsrv]

链路有两种：
  veth : 不丢包、不限速，测纯转发效率（吞吐 / CPU）
  emu  : bench/linkem 用户态仿真，测时延 + 丢包 + 限速 + 瓶颈队列

用法：
  bench/run.py --t2d new=build/T2D --t2d old=/path/to/old --suite all --out bench/results
"""
import argparse, json, os, re, shutil, signal, statistics, subprocess, sys, tempfile, threading, time

CLI, SRV = "t2dcli", "t2dsrv"
LANC, LANS = "t2dlanc", "t2dlans"  # 万兆测试中 T2D 两侧的“局域网主机”
CL, SL = "10.73.0", "10.74.0"
A, B = "10.71.0.1", "10.71.0.2"
WA, WB = "10.72.0.1", "10.72.0.2"
ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
HZ = os.sysconf("SC_CLK_TCK")


def sh(cmd, check=True, **kw):
    r = subprocess.run(cmd, shell=isinstance(cmd, str), capture_output=True, text=True, **kw)
    if check and r.returncode != 0:
        raise RuntimeError(f"{cmd}: rc={r.returncode} {r.stderr.strip()} {r.stdout.strip()[-400:]}")
    return r.stdout


def cpu(pid):
    try:
        f = open(f"/proc/{pid}/stat").read().rsplit(")", 1)[1].split()
        return (int(f[11]) + int(f[12])) / HZ
    except OSError:
        return 0.0


def rss_mb(pid, key="VmHWM"):
    try:
        for l in open(f"/proc/{pid}/status"):
            if l.startswith(key):
                return int(l.split()[1]) / 1024
    except OSError:
        pass
    return 0.0


class Env:
    def __init__(self, bindir, link, outer_cc="cubic", mem_max=212992, allowed_cc=None, drop_caps=()):
        """link: None 表示 veth；否则为 dict(rate,delay,loss,queue,...)，delay 为单向时延。

        默认采用主流发行版的出厂内核参数（rmem_max/wmem_max=212992，tcp_rmem/tcp_wmem 上限 6MB/4MB，cubic）。
        drop_caps / allowed_cc 用于模拟低权限容器或没有 BBR 的主机，只影响 T2D 进程。"""
        tcp_rmem, tcp_wmem = f"4096 131072 {max(6291456, mem_max)}", f"4096 16384 {max(4194304, mem_max)}"
        self.drop_caps = drop_caps
        self.saved = {k: sh(["sysctl", "-n", k]).strip() for k in ("net.core.rmem_max", "net.core.wmem_max", "net.ipv4.tcp_allowed_congestion_control")}
        for k in ("rmem_max", "wmem_max"):
            sh(["sysctl", "-qw", f"net.core.{k}={mem_max}"])
        self.bin, self.link = bindir, link
        self.procs, self.tmp = [], tempfile.mkdtemp(prefix="t2dbench-")
        self.cleanup_ns()
        # 非初始 netns 只能把“非受限”的拥塞算法设为默认值
        sh(["sysctl", "-qw", "net.ipv4.tcp_allowed_congestion_control=" + (allowed_cc or sh("sysctl -n net.ipv4.tcp_available_congestion_control").strip())])
        for ns in (CLI, SRV):
            sh(f"ip netns add {ns}")
            sh(f"ip -n {ns} link set lo up")
        if link is None:
            sh(f"ip link add v-cli netns {CLI} type veth peer name v-srv netns {SRV}")
            devs = ("v-cli", "v-srv")
        else:
            gso = link.get("rate", 0) >= 2000  # 逐包仿真在 2Gbps 以上会先耗尽 CPU
            prof = ",".join(f"{k}={v}" for k, v in link.items() if k not in ("up", "down"))
            up = ",".join(filter(None, [prof] + [f"{k}={v}" for k, v in link.get("up", {}).items()]))
            down = ",".join(filter(None, [prof] + [f"{k}={v}" for k, v in link.get("down", {}).items()]))
            self.emu = self.spawn([f"{bindir}/linkem", "-a", "emu-a", "-b", "emu-b", "-ab", up, "-ba", down] + (["-gso"] if gso else []), out="linkem")
            time.sleep(0.3)
            sh(f"ip link set emu-a netns {CLI}")
            sh(f"ip link set emu-b netns {SRV}")
            devs = ("emu-a", "emu-b")
        for ns, dev, ip in ((CLI, devs[0], A), (SRV, devs[1], B)):
            sh(f"ip -n {ns} addr add {ip}/24 dev {dev}")
            sh(f"ip -n {ns} link set {dev} mtu 1500 txqueuelen 10000 up")
            for k, v in (("tcp_congestion_control", outer_cc), ("tcp_rmem", tcp_rmem), ("tcp_wmem", tcp_wmem)):
                sh(["ip", "netns", "exec", ns, "sysctl", "-qw", f"net.ipv4.{k}={v}"])
        self.t2d = None
        self.app = (CLI, SRV)  # 内层业务两端所在的命名空间

    def spawn(self, cmd, ns=None, out=None):
        if ns:
            cmd = ["ip", "netns", "exec", ns] + cmd
        f = open(f"{self.tmp}/{out or 'null'}.log", "w")
        p = subprocess.Popen(cmd, stdout=f, stderr=subprocess.STDOUT, start_new_session=True)
        self.procs.append(p)
        return p

    def start_t2d(self, binary, crypto="none", listen="127.0.0.1:51820", backend="127.0.0.1:51820"):
        c = {"type": crypto, "password": "" if crypto in ("none", "xor") else "bench-password"}
        common = {"session_timeout": 300, "buffer_size": 4194304, "log_level": "info",
                  "upstream_crypto": c, "downstream_crypto": c}
        srv = {"mode": "server", "upstream_port": "0.0.0.0:9001", "downstream_port": "0.0.0.0:9002", "backend_addr": backend,
               "reconnect_interval": 5, "max_packet_size": 65536, **common}
        cli = {"mode": "client", "listen_addr": listen, "server_upstream": f"{B}:9001", "server_downstream": f"{B}:9002",
               "reconnect_interval": 1, "reconnect_max_interval": 16, "reconnect_jitter_ms": 250, "max_packet_size": 1500, **common}
        for n, cfg in (("srv", srv), ("cli", cli)):
            json.dump(cfg, open(f"{self.tmp}/{n}.json", "w"))
        wrap = []
        if self.drop_caps:
            caps = ",".join("-" + c for c in self.drop_caps)
            wrap = ["setpriv", f"--bounding-set={caps}", f"--inh-caps={caps}"]
        s = self.spawn(wrap + [binary, "-config", f"{self.tmp}/srv.json"], SRV, "t2d-srv")
        time.sleep(0.4)
        c_ = self.spawn(wrap + [binary, "-config", f"{self.tmp}/cli.json"], CLI, "t2d-cli")
        self.t2d = (c_, s)
        self.runaway = None
        threading.Thread(target=self.watch_memory, daemon=True).start()
        time.sleep(1.5)

    def watch_memory(self, limit_mb=8192):
        """旧版下行过载时内存无上限增长，万兆下几秒就会耗尽整机内存；超限即终止并记录。"""
        while all(p.poll() is None for p in self.t2d):
            for p in self.t2d:
                if (m := rss_mb(p.pid, "VmRSS")) > limit_mb:
                    self.runaway = f"memory runaway: {m / 1024:.1f} GiB"
                    p.kill()
                    return
            time.sleep(0.05)

    def start_wg(self, endpoint):
        keys = {}
        for n in ("c", "s"):
            keys[n] = sh("wg genkey").strip()
            open(f"{self.tmp}/{n}.key", "w").write(keys[n])
        pub = {n: sh("wg pubkey", input=keys[n]).strip() for n in keys}
        for n, ns, ip, peer, ep in (("c", CLI, WA, "s", endpoint), ("s", SRV, WB, "c", None)):
            env_dev = f"t2dwg{n}"
            self.spawn([f"{self.bin}/wireguard", "-f", env_dev], ns, f"wg-{n}")
            for _ in range(50):
                if os.path.exists(f"/var/run/wireguard/{env_dev}.sock"):
                    break
                time.sleep(0.1)
            cmd = ["ip", "netns", "exec", ns, "wg", "set", env_dev, "private-key", f"{self.tmp}/{n}.key"]
            if n == "s":
                cmd += ["listen-port", "51820"]
            cmd += ["peer", pub[peer], "allowed-ips", "0.0.0.0/0"]
            if ep:
                cmd += ["endpoint", ep]
            sh(cmd)
            sh(f"ip -n {ns} addr add {ip}/24 dev {env_dev}")
            sh(f"ip -n {ns} link set {env_dev} mtu 1420 up")
        self.spawn([f"{self.bin}/udpbench", "server", "-listen", f"{WB}:7000"], SRV, "ub-wg")
        # 等待 WireGuard 握手完成
        out = self.ns(CLI, [f"{self.bin}/udpbench", "client", "-to", f"{WB}:7000", "-dir", "up", "-mbps", "0.1", "-size", "100", "-dur", "200ms"], timeout=60)
        if json.loads(out)["received"] == 0:
            raise RuntimeError("wireguard not reachable")

    def start_lan(self):
        """在 T2D 两侧各接一台“局域网主机”。"""
        for ns, lan, net in ((CLI, LANC, CL), (SRV, LANS, SL)):
            sh(f"ip netns add {lan}")
            sh(f"ip link add lan0 netns {ns} type veth peer name eth0 netns {lan}")
            for n, dev, ip in ((ns, "lan0", f"{net}.1"), (lan, "eth0", f"{net}.2")):
                # 关闭隧道分段卸载：否则 veth 会把 64KB 的 VXLAN 聚合包原样交给对端，而真实网卡收到的是一个个独立报文
                sh(["ip", "netns", "exec", n, "ethtool", "-K", dev, "tx-udp_tnl-segmentation", "off", "tx-udp_tnl-csum-segmentation", "off"])
                sh(f"ip -n {n} addr add {ip}/24 dev {dev}")
                sh(f"ip -n {n} link set {dev} mtu 1500 txqueuelen 10000 up")
            sh(f"ip -n {lan} link set lo up")
            # 物理网卡默认带 GRO；veth 需要显式打开才会启用 NAPI 合并
            sh(["ip", "netns", "exec", ns, "ethtool", "-K", "lan0", "gro", "on"])
            # 同理，让内层校验和在出口处真正算好；否则用户态会读到未完成的校验和
            sh(["ip", "netns", "exec", lan, "ethtool", "-K", "eth0", "tx", "off"])
            for k in ("tcp_rmem", "tcp_wmem"):
                sh(["ip", "netns", "exec", lan, "sysctl", "-qw", f"net.ipv4.{k}=4096 131072 {256 << 20}"])
        self.app = (LANC, LANS)

    def start_vxlan(self):
        """用内核 VXLAN 充当内层隧道。wireguard-go 自身就跑不到万兆，会掩盖被测对象；VXLAN 不加密且由内核处理，开销小得多。

        VXLAN 的回程目的端口由配置决定而不是跟随来源，因此先触发一次会话，再把 T2D 服务端的后端套接字端口写入 FDB。"""
        for ns, net, ip, port in ((LANC, CL, WA, 4790), (LANS, SL, WB, 51820)):
            sh(f"ip -n {ns} link add vx0 type vxlan id 7 local {net}.2 dstport {port} srcport {port} {port + 1} nolearning dev eth0")
            sh(f"ip -n {ns} addr add {ip}/24 dev vx0")
            sh(f"ip -n {ns} link set vx0 mtu 1420 txqueuelen 10000 up")
        if not self.t2d:  # 参照：不经过 T2D，由中间主机直接路由
            for a, b, net, gw, lan in ((CLI, SRV, SL, B, LANC), (SRV, CLI, CL, A, LANS)):
                sh(["ip", "netns", "exec", a, "sysctl", "-qw", "net.ipv4.ip_forward=1"])
                sh(f"ip -n {a} route add {net}.0/24 via {gw}")
                sh(f"ip -n {lan} route add default via {(CL if lan == LANC else SL)}.1")
            sh(["bridge", "-n", LANC, "fdb", "append", "00:00:00:00:00:00", "dev", "vx0", "dst", f"{SL}.2", "port", "51820"])
            sh(["bridge", "-n", LANS, "fdb", "append", "00:00:00:00:00:00", "dev", "vx0", "dst", f"{CL}.2", "port", "4790"])
            return
        fdb = lambda ns, net, port: sh(["bridge", "-n", ns, "fdb", "append", "00:00:00:00:00:00", "dev", "vx0", "dst", f"{net}.1", "port", str(port)])
        fdb(LANC, CL, 51820)
        for _ in range(30):
            subprocess.run(["ip", "netns", "exec", LANC, "bash", "-c", f"echo > /dev/udp/{WB}/9"], capture_output=True)
            time.sleep(0.2)
            out = sh(["ip", "netns", "exec", SRV, "ss", "-unH", "state", "established", "( dport = :51820 )"]).split()
            if out:
                break
        else:
            raise RuntimeError("t2d did not create a backend session")
        fdb(LANS, SL, int(out[2].rsplit(":", 1)[1]))
        self.spawn([f"{self.bin}/udpbench", "server", "-listen", f"{WB}:7000"], LANS, "ub-vx")
        out = self.ns(LANC, [f"{self.bin}/udpbench", "client", "-to", f"{WB}:7000", "-dir", "up", "-mbps", "0.1", "-size", "100", "-dur", "200ms"], timeout=60)
        if json.loads(out)["received"] == 0:
            raise RuntimeError("vxlan not reachable")

    def usage(self):
        return [cpu(p.pid) for p in self.t2d] if self.t2d else [0, 0]

    def rss(self):
        return [round(rss_mb(p.pid), 1) for p in self.t2d] if self.t2d else [0, 0]

    def t2d_stats(self):
        """停止 T2D 并取回退出时打印的统计行。"""
        out = []
        for p, n in zip(self.t2d or (), ("cli", "srv")):
            p.terminate()
            try:
                p.wait(5)
            except subprocess.TimeoutExpired:
                p.kill()
            out += [l.split("] ", 2)[-1].strip() for l in open(f"{self.tmp}/t2d-{n}.log") if "[STATS]" in l][-2:]
        return out

    def ns(self, ns, cmd, timeout=120):
        return sh(["ip", "netns", "exec", ns] + cmd, timeout=timeout)

    def iperf_server(self, bind):
        p = self.spawn(["iperf3", "-s", "-J", "-B", bind], self.app[1], f"iperf-{bind}")
        time.sleep(0.3)
        return p

    def iperf(self, host, cc, dur=15, reverse=False, parallel=1, omit=3, bidir=False):
        cmd = ["iperf3", "-c", host, "-C", cc, "-t", str(dur), "-O", str(omit), "-P", str(parallel), "-J", "--connect-timeout", "10000"]
        if bidir:
            cmd.append("--bidir")
        elif reverse:
            cmd += ["-R", "--get-server-output"]
        try:
            j = json.loads(self.ns(self.app[0], cmd, timeout=dur + omit + 40))
        except (RuntimeError, subprocess.TimeoutExpired, ValueError) as e:
            return {"mbps": 0.0, "error": str(e)[:200]}
        iv = [i["sum"]["bits_per_second"] / 1e6 for i in j["intervals"] if not i["sum"].get("omitted")]
        r = {"mbps": j["end"]["sum_received"]["bits_per_second"] / 1e6, "retrans": j["end"]["sum_sent"].get("retransmits", 0),
             "min_1s": min(iv), "stdev": statistics.pstdev(iv)}
        if bidir:
            r["mbps_reverse"] = j["end"]["sum_received_bidir_reverse"]["bits_per_second"] / 1e6
        sender = j.get("server_output_json", j) if reverse else j
        st = [s for i in sender.get("intervals", []) for s in i["streams"] if s.get("rtt")]
        if st:
            r["inner_rtt_ms"] = statistics.mean(s["rtt"] for s in st) / 1000
            r["series"] = [(round(s["bits_per_second"] / 1e6, 1), s["snd_cwnd"] // 1368, s["rtt"] // 1000, s.get("retransmits", 0)) for s in st]
        return r

    def cleanup_ns(self):
        for ns in (CLI, SRV, LANC, LANS):
            subprocess.run(f"ip netns pids {ns} 2>/dev/null | xargs -r kill -9; ip netns del {ns}", shell=True, capture_output=True)

    def close(self):
        for p in reversed(self.procs):
            p.terminate()
        for p in self.procs:
            try:
                p.wait(3)
            except subprocess.TimeoutExpired:
                p.kill()
        emu = open(f"{self.tmp}/linkem.log").read() if self.link is not None else ""
        self.cleanup_ns()
        for k, v in self.saved.items():
            sh(["sysctl", "-qw", f"{k}={v}"], check=False)
        shutil.rmtree(self.tmp, ignore_errors=True)
        return emu

    def __enter__(self):
        return self

    def __exit__(self, *a):
        self.close()


# ------------------------------------------------------------------ 测试项

def udp_test(bindir, binary, crypto, direction, size=1420, mbps=0, dur=8, link=None, outer_cc="cubic", **env):
    """裸 UDP 灌包：转发效率。"""
    with Env(bindir, link, outer_cc, **env) as e:
        e.spawn([f"{bindir}/udpbench", "server", "-listen", "127.0.0.1:51820"], SRV, "ub")
        e.start_t2d(binary, crypto)
        u0 = e.usage()
        try:
            r = json.loads(e.ns(CLI, [f"{bindir}/udpbench", "client", "-to", "127.0.0.1:51820", "-dir", direction, "-size", str(size),
                                      "-mbps", str(mbps), "-dur", f"{dur}s"], timeout=dur + 60))
        except RuntimeError as x:
            raise RuntimeError(e.runaway or str(x)) from None
        if e.runaway:
            return {"error": e.runaway}
        u1 = e.usage()
        c = [b - a for a, b in zip(u0, u1)]
        gbit = r["received"] * size * 8 / 1e9
        r.update(cpu_client_s=c[0], cpu_server_s=c[1], cpu_s_per_gbit=sum(c) / gbit if gbit else None, rss_mb=e.rss(), t2d_stats=e.t2d_stats())
        return r


def echo_test(bindir, binary, link, outer_cc="cubic", size=120, pps=60, dur=30, crypto="aes-128-gcm", **env):
    """低速率小包往返时延（游戏/语音/DNS 类业务）。binary 为 None 时为裸 UDP 直连对照。"""
    with Env(bindir, link, outer_cc, **env) as e:
        host = "127.0.0.1" if binary else B
        e.spawn([f"{bindir}/udpbench", "server", "-listen", f"{host}:51820"], SRV, "ub")
        if binary:
            e.start_t2d(binary, crypto)
        return json.loads(e.ns(CLI, [f"{bindir}/udpbench", "client", "-to", f"{host}:51820", "-dir", "echo", "-size", str(size),
                                     "-pps", str(pps), "-dur", f"{dur}s"], timeout=dur + 60))


def wg_test(bindir, binary, link, outer_cc, inner_cc, reverse=True, dur=15, crypto="aes-128-gcm", parallel=1, probe=False, **env):
    """内层 TCP over WireGuard over (T2D | 裸 UDP)。probe=True 时同时测满载下的隧道内时延。"""
    with Env(bindir, link, outer_cc, **env) as e:
        if binary:
            e.start_t2d(binary, crypto)
            e.start_wg("127.0.0.1:51820")
        else:
            e.start_wg(f"{B}:51820")
        e.iperf_server(WB)
        u0 = e.usage()
        pr = None
        if probe:
            pr = subprocess.Popen(["ip", "netns", "exec", CLI, f"{bindir}/udpbench", "client", "-to", f"{WB}:7000", "-dir", "echo",
                                   "-size", "120", "-pps", "50", "-dur", f"{dur}s"], stdout=subprocess.PIPE, text=True)
        r = e.iperf(WB, inner_cc, dur, reverse, parallel)
        if pr:
            out, _ = pr.communicate(timeout=60)
            p = json.loads(out)
            r.update({f"probe_{k}": p[k] for k in ("loss_pct", "lat_p50_ms", "lat_p99_ms", "lat_max_ms")})
        u1 = e.usage()
        r["cpu_s"] = sum(u1) - sum(u0)
        r["rss_mb"] = e.rss()
        r["t2d_stats"] = e.t2d_stats()
        return r


def vx_test(bindir, binary, link, inner_cc, outer_cc="cubic", reverse=True, dur=6, crypto="aes-128-gcm", parallel=4, bidir=False, **env):
    """万兆场景：内层 TCP over VXLAN over T2D。内核缓冲放大到 256MB，避免内层 TCP 自身的窗口成为瓶颈。"""
    env.setdefault("mem_max", 256 << 20)
    with Env(bindir, link, outer_cc, **env) as e:
        e.start_lan()
        if binary:
            e.start_t2d(binary, crypto, listen=f"{CL}.1:51820", backend=f"{SL}.2:51820")
        e.start_vxlan()
        e.iperf_server(WB)
        u0, t0 = e.usage(), time.time()
        r = e.iperf(WB, inner_cc, dur, reverse, parallel, omit=2, bidir=bidir)
        u1 = e.usage()
        r["cpu_cores"] = [round((b - a) / (time.time() - t0), 2) for a, b in zip(u0, u1)]
        r["cpu_s"] = sum(u1) - sum(u0)
        r["rss_mb"] = e.rss()
        r["t2d_stats"] = e.t2d_stats()
        return r


def idle_test(bindir, binary, dur=20):
    """建立会话后空闲时的 CPU 占用（单核百分比，两端合计）。"""
    with Env(bindir, None) as e:
        e.spawn([f"{bindir}/udpbench", "server", "-listen", "127.0.0.1:51820"], SRV, "ub")
        e.start_t2d(binary, "aes-128-gcm")
        e.ns(CLI, [f"{bindir}/udpbench", "client", "-to", "127.0.0.1:51820", "-dir", "up", "-mbps", "1", "-dur", "1s"])
        time.sleep(1)
        u0 = sum(e.usage())
        time.sleep(dur)
        return {"idle_cpu_pct": 100 * (sum(e.usage()) - u0) / dur, "rss_mb": e.rss()}


def outage_test(bindir, binary, secs):
    """链路完全中断 secs 秒；返回恢复后业务重新连通所需的时间。"""
    link = dict(rate=100, delay="40ms", loss=0, outage_at="11s", outage_for=f"{secs}s")
    with Env(bindir, link) as e:
        e.spawn([f"{bindir}/udpbench", "server", "-listen", "127.0.0.1:51820"], SRV, "ub")
        e.start_t2d(binary, "aes-128-gcm")
        r = json.loads(e.ns(CLI, [f"{bindir}/udpbench", "client", "-to", "127.0.0.1:51820", "-dir", "echo", "-size", "120",
                                  "-pps", "50", "-dur", f"{secs + 25}s"], timeout=secs + 90))
        # 中断期间发出的包若被缓存到恢复后才送达，其最大时延 = 中断时长 + 恢复耗时；若被丢弃则由丢包时长推出
        lost_s = (r["sent"] - r["received"]) / 50
        r["recover_s"] = max(r["lat_max_ms"] / 1000, lost_s) - secs
        return r


# ------------------------------------------------------------------ 套件

INNER = ("cubic", "bbr")


def suites_10g(bindir, bins, reps):
    """万兆链路。UDP 负载以 9Gbps 恒速发送（链路扣除包头后约 9.3Gbps），统计去掉起步 2 秒后的稳态。"""
    new, old = bins["new"], bins.get("old")
    link = lambda loss, delay: dict(rate=10000, delay=delay, loss=loss, queue=20 if delay == "5ms" else 50)
    vs = [("new", new, "cubic", {})]
    if old:  # 旧版分别取出厂系统参数，以及手工调到最优（BBR + 64MB 缓冲）
        vs += [("old", old, "cubic", {}), ("old+bbr+64M", old, "bbr", {"mem_max": 64 << 20})]
    def udp(b, c, d, lk, cc="cubic", dur=12, mbps=9000, **k):
        return lambda: udp_test(bindir, b, c, d, mbps=mbps, dur=dur, link=lk, outer_cc=cc, **k)

    aes = "aes-128-gcm"
    # 上行方向：旧版在该方向有背压，不会内存失控，能代表它的最好水平；新版两个方向实现相同
    for rtt, delay in ((10, "5ms"), (80, "40ms")):
        for loss in (0, 0.01, 0.1, 1, 3):
            for n, b, cc, env in vs:
                yield "10g-udp", f"{rtt}ms|{loss}%", n, reps, udp(b, aes, "up", link(loss, delay), cc, **env)
    for c in ("none", "aes-128-gcm", "aes-256-gcm", "chacha20-poly1305", "xchacha20-poly1305"):
        for n, b, cc, env in vs:
            if n != "old":
                yield "10g-cipher", c, n, reps, udp(b, c, "up", link(0, "5ms"), cc, dur=8, **env)
    for n, b, cc, env in vs:
        if n != "old":
            yield "10g-down", "down|10ms|0%", n, reps, udp(b, aes, "down", link(0, "5ms"), cc, dur=8, **env)
            yield "10g-small", "up|128B", n, reps, udp(b, aes, "up", link(0, "5ms"), cc, dur=8, size=128, mbps=3000, **env)
    for load in (3000, 6000):
        for loss in (0, 1):
            for n, b, cc, env in vs:
                if n != "old":
                    yield "10g-load", f"{load}Mbps|{loss}%", n, reps, udp(b, aes, "up", link(loss, "5ms"), cc, dur=8, mbps=load, **env)
    for loss in (0, 0.1, 1):
        for inner in INNER:
            for n, b, cc, env in [("direct", None, "cubic", {})] + [v for v in vs if v[0] != "old"]:
                env = {k: v for k, v in env.items() if k != "mem_max"}
                yield "10g-tcp", f"{loss}%|{inner}", n, reps, lambda b=b, cc=cc, env=env, inner=inner, loss=loss: vx_test(bindir, b, link(loss, "5ms"), inner, cc, dur=8, **env)


def suites(bindir, bins, reps):
    """生成 (套件, 场景, 变体, 次数, 函数)。变体 direct 为不经过 T2D 的裸 WireGuard/UDP。"""
    new, old = bins["new"], bins.get("old")
    wan = lambda loss, rate=200, delay="40ms", **k: dict(rate=rate, delay=delay, loss=loss, queue=100, **k)
    variants = [("direct", None, "cubic", {}), ("new", new, "cubic", {})]
    if old:
        variants[1:1] = [("old", old, "cubic", {}), ("old+bbr", old, "bbr", {})]
    core = [v for v in variants if v[0] != "old"]

    def wg(suite, scene, link, vs, n=reps, **kw):
        for inner in INNER:
            for name, b, cc, env in vs:
                yield suite, f"{scene}|{inner}", name, n, (lambda b=b, cc=cc, env=env, inner=inner: wg_test(bindir, b, link, cc, inner, dur=12, **kw, **env))

    both = [("new", new)] + ([("old", old)] if old else [])
    for c in ("none", "aes-128-gcm", "aes-256-gcm", "chacha20-poly1305", "xchacha20-poly1305"):
        for d in ("up", "down"):
            for n, b in both:
                yield "forward", f"{c}|{d}|1420", n, 1, lambda b=b, c=c, d=d: udp_test(bindir, b, c, d, dur=6)
    for d in ("up", "down"):
        for n, b in both:
            yield "forward", f"none|{d}|128", n, 1, lambda b=b, d=d: udp_test(bindir, b, "none", d, size=128, dur=6)
            yield "steady", f"aes-128-gcm|{d}|1Gbps", n, 1, lambda b=b, d=d: udp_test(bindir, b, "aes-128-gcm", d, mbps=1000, dur=8)
    for n, b in both:
        yield "idle", "idle", n, 1, lambda b=b: idle_test(bindir, b)
        for s in (3, 10, 30):
            yield "outage", f"{s}s", n, 1, lambda b=b, s=s: outage_test(bindir, b, s)
    for loss in (0, 1, 5):
        for n, b, cc, _ in variants:
            yield "latency", f"120B@60pps|{loss}%", n, 1, lambda b=b, cc=cc, loss=loss: echo_test(bindir, b, wan(loss, 100), cc)
    for loss in (0, 0.1, 1, 3, 10):
        yield from wg("loss", f"{loss}%", wan(loss), variants)
    if old:
        tuned = [("old+bbr+32M", old, "bbr", {"mem_max": 32 << 20})]
        for loss in (0, 1):
            yield from wg("loss", f"{loss}%", wan(loss), tuned)
    for d, rtt in (("10ms", 20), ("100ms", 200)):
        yield from wg("rtt", f"{rtt}ms", wan(1, delay=d), core)
    yield from wg("burst", "50M 60ms 2% burst4 jitter10", wan(2, 50, "30ms", burst=4, jitter="10ms"), core)
    yield from wg("upload", "1%", wan(1), core, reverse=False)
    yield from wg("parallel", "8 flows 1%", wan(1), core, parallel=8)
    for loss in (0, 1):
        yield from wg("bufferbloat", f"{loss}%", wan(loss, 100), core, n=2, probe=True)
    caps = ("net_admin", "net_raw")
    yield from wg("degraded", "1%", wan(1), [
        ("no NET_RAW", new, "cubic", {"drop_caps": ("net_raw",)}),
        ("no caps", new, "cubic", {"drop_caps": caps}),
        ("no caps, no BBR", new, "cubic", {"drop_caps": caps, "allowed_cc": "reno cubic"})])


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--t2d", action="append", required=True, metavar="new=PATH|old=PATH")
    ap.add_argument("--suite", default="all", help="10g（或 10g-udp 等子项），或逗号分隔：forward,steady,idle,outage,latency,loss,rtt,burst,upload,parallel,bufferbloat,degraded")
    ap.add_argument("--reps", type=int, default=3)
    ap.add_argument("--only", default="", help="只运行 '场景/变体' 匹配该正则的项，可配合更大的 --reps 为波动大的场景补充采样")
    ap.add_argument("--bin", default=os.path.join(ROOT, "build", "bench"), help="linkem / udpbench / wireguard 所在目录，缺失时自动构建")
    ap.add_argument("--out", default=os.path.join(ROOT, "build", "bench", "results.jsonl"))
    a = ap.parse_args()
    if os.geteuid() != 0:
        sys.exit("需要 root")
    os.makedirs(a.bin, exist_ok=True)
    for tool in ("linkem", "udpbench"):
        sh(["go", "build", "-o", f"{a.bin}/{tool}", f"./bench/{tool}"], cwd=ROOT)
    if not os.path.exists(f"{a.bin}/wireguard"):
        sh(["go", "install", "golang.zx2c4.com/wireguard@latest"], env={**os.environ, "GOBIN": a.bin})
    bins = {k: os.path.abspath(v) for k, v in (x.split("=", 1) for x in a.t2d)}
    want = None if a.suite == "all" else set(a.suite.split(","))
    done = {}
    if os.path.exists(a.out):  # 断点续跑
        for l in open(a.out):
            r = json.loads(l)
            k = (r["suite"], r["scene"], r["variant"])
            done[k] = done.get(k, 0) + 1
    plan = suites_10g(a.bin, bins, a.reps) if a.suite.startswith("10g") else suites(a.bin, bins, a.reps)
    if a.suite == "10g":
        want = None
    for suite, scene, variant, n, fn in plan:
        if (want and suite not in want) or not re.search(a.only, f"{scene}/{variant}"):
            continue
        for i in range(done.get((suite, scene, variant), 0), n):
            try:
                r = fn()
            except Exception as e:  # 单项失败不影响其余测试，但必须留下记录
                r = {"error": f"{type(e).__name__}: {e}"[:300]}
            r.pop("series", None)
            with open(a.out, "a") as f:
                f.write(json.dumps({"suite": suite, "scene": scene, "variant": variant, "rep": i, **r}) + "\n")
            show = {k: round(v, 2) for k, v in r.items() if isinstance(v, (int, float))}
            print(f"[{suite}] {scene} / {variant} #{i}: {r.get('error') or show}", flush=True)


if __name__ == "__main__":
    main()
