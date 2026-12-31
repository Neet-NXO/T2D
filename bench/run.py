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
import argparse, json, os, shutil, signal, statistics, subprocess, sys, tempfile, time

CLI, SRV = "t2dcli", "t2dsrv"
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
            prof = ",".join(f"{k}={v}" for k, v in link.items() if k not in ("up", "down"))
            up = ",".join(filter(None, [prof] + [f"{k}={v}" for k, v in link.get("up", {}).items()]))
            down = ",".join(filter(None, [prof] + [f"{k}={v}" for k, v in link.get("down", {}).items()]))
            self.emu = self.spawn([f"{bindir}/linkem", "-a", "emu-a", "-b", "emu-b", "-ab", up, "-ba", down], out="linkem")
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

    def spawn(self, cmd, ns=None, out=None):
        if ns:
            cmd = ["ip", "netns", "exec", ns] + cmd
        f = open(f"{self.tmp}/{out or 'null'}.log", "w")
        p = subprocess.Popen(cmd, stdout=f, stderr=subprocess.STDOUT, start_new_session=True)
        self.procs.append(p)
        return p

    def start_t2d(self, binary, crypto="none", listen=f"127.0.0.1:51820"):
        c = {"type": crypto, "password": "" if crypto in ("none", "xor") else "bench-password"}
        common = {"session_timeout": 300, "buffer_size": 4194304, "log_level": "info",
                  "upstream_crypto": c, "downstream_crypto": c}
        srv = {"mode": "server", "upstream_port": "0.0.0.0:9001", "downstream_port": "0.0.0.0:9002", "backend_addr": "127.0.0.1:51820",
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
        time.sleep(1.5)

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
        p = self.spawn(["iperf3", "-s", "-J", "-B", bind], SRV, f"iperf-{bind}")
        time.sleep(0.3)
        return p

    def iperf(self, host, cc, dur=15, reverse=False, parallel=1, omit=3):
        cmd = ["iperf3", "-c", host, "-C", cc, "-t", str(dur), "-O", str(omit), "-P", str(parallel), "-J", "--connect-timeout", "10000"]
        if reverse:
            cmd += ["-R", "--get-server-output"]
        try:
            j = json.loads(self.ns(CLI, cmd, timeout=dur + omit + 40))
        except (RuntimeError, subprocess.TimeoutExpired, ValueError) as e:
            return {"mbps": 0.0, "error": str(e)[:200]}
        iv = [i["sum"]["bits_per_second"] / 1e6 for i in j["intervals"] if not i["sum"].get("omitted")]
        r = {"mbps": j["end"]["sum_received"]["bits_per_second"] / 1e6, "retrans": j["end"]["sum_sent"].get("retransmits", 0),
             "min_1s": min(iv), "stdev": statistics.pstdev(iv)}
        sender = j.get("server_output_json", j) if reverse else j
        st = [s for i in sender.get("intervals", []) for s in i["streams"] if s.get("rtt")]
        if st:
            r["inner_rtt_ms"] = statistics.mean(s["rtt"] for s in st) / 1000
            r["series"] = [(round(s["bits_per_second"] / 1e6, 1), s["snd_cwnd"] // 1368, s["rtt"] // 1000, s.get("retransmits", 0)) for s in st]
        return r

    def cleanup_ns(self):
        for ns in (CLI, SRV):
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
        r = json.loads(e.ns(CLI, [f"{bindir}/udpbench", "client", "-to", "127.0.0.1:51820", "-dir", direction, "-size", str(size),
                                  "-mbps", str(mbps), "-dur", f"{dur}s"], timeout=dur + 60))
        u1 = e.usage()
        c = [b - a for a, b in zip(u0, u1)]
        gbit = r["received"] * size * 8 / 1e9
        r.update(cpu_client_s=c[0], cpu_server_s=c[1], cpu_s_per_gbit=sum(c) / gbit if gbit else None, rss_mb=e.rss())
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
