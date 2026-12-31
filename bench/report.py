#!/usr/bin/env python3
"""把 bench/run.py 产生的 results.jsonl 汇总为 Markdown 表格（多次测试取中位数，括号内为最小~最大值）。"""
import json, statistics as st, sys
from collections import defaultdict

rows = [json.loads(l) for l in open(sys.argv[1] if len(sys.argv) > 1 else "build/bench/results.jsonl")]
data = defaultdict(list)
for r in rows:
    data[(r["suite"], r["scene"], r["variant"])].append(r)
NAMES = {"direct": "裸 WireGuard", "old": "旧版（外层 CUBIC）", "old+bbr": "旧版（系统改 BBR）", "old+bbr+32M": "旧版（BBR + 32MB 缓冲）", "new": "**新版**"}


def scenes(suite):
    return list(dict.fromkeys(k[1] for k in data if k[0] == suite))


def variants(suite):
    order = ["direct", "old", "old+bbr", "old+bbr+32M", "new"]
    vs = dict.fromkeys(k[2] for k in data if k[0] == suite)
    return sorted(vs, key=lambda v: order.index(v) if v in order else 99)


def val(suite, scene, variant, key, fmt="{:.0f}", span=True):
    rs = data.get((suite, scene, variant), [])
    v = [r[key] for r in rs if r.get(key) is not None and "error" not in r]
    if not v:
        return "失败" if rs else "—"
    m = fmt.format(st.median(v))
    if span and len(v) > 1:
        lo, hi = fmt.format(min(v)), fmt.format(max(v))
        if lo != hi:
            m += f" ({lo}~{hi})"
    return m


def table(head, body):
    print("| " + " | ".join(head) + " |")
    print("|" + "---|" * len(head))
    for b in body:
        print("| " + " | ".join(b) + " |")
    print()


def inner_table(suite, key="mbps", fmt="{:.0f}", cols=None):
    vs = cols or variants(suite)
    for inner in ("cubic", "bbr"):
        ss = [s for s in scenes(suite) if s.endswith("|" + inner)]
        if not ss:
            continue
        print(f"内层 TCP 使用 **{inner.upper()}**：\n")
        table(["场景"] + [NAMES.get(v, v) for v in vs], [[s.split("|")[0]] + [val(suite, s, v, key, fmt) for v in vs] for s in ss])


print("## loss\n"); inner_table("loss")
print("### 内层 RTT\n"); inner_table("loss", "inner_rtt_ms")
print("### CPU（两端合计，秒/Gbit）\n")
for r in rows:
    if r.get("cpu_s") and r.get("mbps") and r["variant"] != "direct":
        r["cpu_gbit"] = r["cpu_s"] / (r["mbps"] * 15 / 1000)
inner_table("loss", "cpu_gbit", "{:.1f}", [v for v in variants("loss") if v != "direct"])
for s in ("rtt", "burst", "upload", "parallel", "degraded"):
    print(f"## {s}\n"); inner_table(s)
print("## bufferbloat\n")
body = []
for s in scenes("bufferbloat"):
    loss, inner = s.split("|")
    for v in variants("bufferbloat"):
        body.append([f"{loss} / {inner.upper()}", NAMES.get(v, v)] + [val("bufferbloat", s, v, k, span=False) for k in ("mbps", "probe_lat_p50_ms", "probe_lat_p99_ms")])
table(["丢包 / 内层", "变体", "吞吐 Mbps", "小包 RTT p50 ms", "p99 ms"], body)
print("## latency\n")
body = []
for s in scenes("latency"):
    for v in variants("latency"):
        body.append([s.split("|")[1], NAMES.get(v, v).replace("裸 WireGuard", "裸 UDP")] + [val("latency", s, v, k, f) for k, f in (("loss_pct", "{:.1f}%"), ("lat_p50_ms", "{:.0f}"), ("lat_p95_ms", "{:.0f}"), ("lat_p99_ms", "{:.0f}"), ("lat_max_ms", "{:.0f}"))])
table(["链路丢包", "变体", "业务丢包", "p50 ms", "p95 ms", "p99 ms", "最大 ms"], body)
print("## forward\n")
body = []
for s in scenes("forward"):
    c, d, size = s.split("|")
    for v in variants("forward"):
        rs = data.get(("forward", s, v), [{}])
        body.append([c, {"up": "上行", "down": "下行"}[d], size, NAMES.get(v, v), val("forward", s, v, "mbps"), val("forward", s, v, "kpps"),
                     val("forward", s, v, "cpu_s_per_gbit", "{:.2f}"), val("forward", s, v, "lat_p50_ms", "{:.0f}"),
                     "{:.0f}".format(max(rs[0].get("rss_mb") or [0]))])
table(["加密", "方向", "包长", "变体", "吞吐 Mbps", "kpps", "CPU 秒/Gbit", "时延 p50 ms", "内存峰值 MB"], body)
print("## steady\n")
body = [[s.split("|")[1], NAMES.get(v, v)] + [val("steady", s, v, k, f) for k, f in (("mbps", "{:.0f}"), ("cpu_s_per_gbit", "{:.2f}"), ("lat_p50_ms", "{:.2f}"), ("lat_p99_ms", "{:.2f}"))]
        for s in scenes("steady") for v in variants("steady")]
table(["方向", "变体", "吞吐 Mbps", "CPU 秒/Gbit", "p50 ms", "p99 ms"], body)
print("## idle / outage\n")
table(["变体", "空闲 CPU（单核 %）"], [[NAMES.get(v, v), val("idle", "idle", v, "idle_cpu_pct", "{:.2f}")] for v in variants("idle")])
table(["中断时长"] + [NAMES.get(v, v) for v in variants("outage")], [[s] + [val("outage", s, v, "recover_s", "{:.1f} 秒") for v in variants("outage")] for s in scenes("outage")])
errs = [r for r in rows if "error" in r]
print(f"共 {len(rows)} 次测试，失败 {len(errs)} 次")
for r in errs:
    print("-", r["suite"], r["scene"], r["variant"], r["error"][:160])
