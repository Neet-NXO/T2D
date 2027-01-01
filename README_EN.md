# T2D

T2D is a `UDP in TCP` forwarder for UDP workloads (WireGuard is a common case), designed for lossy, high-latency Internet paths.

> The wire protocol is now v2 and does not interoperate with v1: **upgrade client and server together**. Configuration files need no changes.

The key point is not just encapsulation. T2D splits the data plane into two independent paths:
- Upstream path: client UDP -> client upstream TCP -> server -> backend UDP
- Downstream path: backend UDP -> server downstream TCP -> client -> client UDP

This gives clear control boundaries for traffic policy, encryption, and IP planning.

## Design Priorities

- Upstream/downstream split: two independent TCP paths with independent reconnect, lane handling, and control messages.
- Directional split encryption: `upstream_crypto` and `downstream_crypto` are fully independent.
- IPv4/IPv6 directional isolation: upstream and downstream addresses are configured separately, so each direction can use different IP families or routes.
- Multi-lane data plane: 5 lanes per direction by default. A single session (one WireGuard interface) uses all of them; a lane only takes data when it can actually send, so a stalled lane never holds others back.
- Loss tolerance: BBR on the outer connections; on lossy paths forward error correction is added automatically and data is read before the kernel's in-order queue releases it, removing TCP-in-TCP head-of-line blocking.
- Low latency: under 1ms of added delay while the link is not saturated. Under saturation the tunnel keeps the bottleneck queue empty, so small packets usually see only 1-2ms extra at the median. Queues are bounded and managed by CoDel, so inner TCP (BBR/CUBIC) sees a real congestion signal.
- Session consistency: the receiver restores per-session order and removes duplicates. Sessions are scoped per client process, so one server can serve several clients.
- Stable tuning defaults: performance-critical knobs are fixed in code to avoid unstable manual tuning.

## Implementation Characteristics

### 1) Real directional separation
Client keeps two distinct remote endpoints:
- upstream target: `server_upstream`
- downstream target: `server_downstream`

Server listens on two distinct ports:
- upstream listener: `upstream_port`
- downstream listener: `downstream_port`

This is physical connection separation, not logical multiplexing on one TCP connection.

### 2) Split encryption by direction
- Upstream: client encrypts, server decrypts (`upstream_crypto`)
- Downstream: server encrypts, client decrypts (`downstream_crypto`)

You can choose different algorithms and passwords per direction.

### 3) IPv4/IPv6 isolation by direction
Because upstream/downstream addresses are independent, you can deploy with:
- upstream on IPv4
- downstream on IPv6

You can also separate by ISP, DC egress, or policy route per direction.

IPv6 works everywhere: local listener, both tunnel directions, backend address and traffic inside the tunnel, including error correction and out-of-band reads. The listen address decides which family is accepted, so the isolation is strict:

| Form | Accepts |
|---|---|
| `:9001` | IPv4 and IPv6 |
| `0.0.0.0:9001` | IPv4 only |
| `[::]:9001` | IPv6 only |

IPv6 addresses need brackets, for example `[2001:db8::1]:9001`. See `CONFIG_GUIDE_EN.md` for details.

### 4) Handling the nesting problems

| Problem | Approach |
|---|---|
| TCP in TCP: one lost segment blocks everything behind it | On lossy paths data is cut into segment-aligned shards with parity, and segments that already arrived are read out of band and decoded immediately |
| TCP in TCP: inner TCP never sees loss and inflates its window | Bounded queue with CoDel |
| TCP in TCP: outer slowdown on random loss, exponential RTO backoff | BBR per connection, RTO capped at 1s |
| TCP in UDP (TCP inside WireGuard): multi-lane reordering looks like loss | Per-session resequencing, waiting at most about 3 RTT for a gap |
| UDP in UDP (voice/games inside WireGuard): occasional stalls | Express path for small packets, delivered on arrival, duplicated on lossy paths |

See `DESIGN.md` for the rationale and `BENCHMARK.md` for measurements (both in Chinese).

Note: client session keys use `netip.AddrPort` with `Unmap`, avoiding duplicate sessions caused by IPv4 vs IPv4-mapped IPv6 representation differences.

## Quick Start

### 1. Build
```bash
go build -o build/t2d ./cmd/t2d
```

### 2. Start server
```bash
./build/t2d -config server_config.json
```

### 3. Start client
```bash
./build/t2d -config client_config.json
```

## Minimal Config

### Client
```json
{
  "mode": "client",
  "listen_addr": "0.0.0.0:51820",
  "server_upstream": "100.10.0.1:9001",
  "server_downstream": "100.10.0.1:9002",
  "reconnect_interval": 1,
  "reconnect_max_interval": 16,
  "reconnect_jitter_ms": 250,
  "session_timeout": 300,
  "buffer_size": 4194304,
  "max_packet_size": 1500,
  "log_level": "info",
  "upstream_crypto": {"type": "none", "password": ""},
  "downstream_crypto": {"type": "none", "password": ""}
}
```

### Server
```json
{
  "mode": "server",
  "upstream_port": ":9001",
  "downstream_port": ":9002",
  "backend_addr": "127.0.0.1:51820",
  "reconnect_interval": 5,
  "session_timeout": 300,
  "buffer_size": 4194304,
  "max_packet_size": 65536,
  "log_level": "info",
  "upstream_crypto": {"type": "none", "password": ""},
  "downstream_crypto": {"type": "none", "password": ""}
}
```

## Production Notes

- Apply separate ACL/rate-limit/audit rules to upstream/downstream ports.
- Use separate routing policies for upstream and downstream; IPv4/IPv6 split is supported by address design.
- Avoid `none` and `xor` in production.
- Make sure the kernel provides BBR (`modprobe tcp_bbr`). T2D enables it for its own connections only; the system default is left alone. Without BBR it falls back to 16 CUBIC lanes and logs a warning, and throughput on lossy paths drops considerably.
- Run as root or grant `CAP_NET_ADMIN` and `CAP_NET_RAW`. T2D works without them, with reduced performance:
  - `CAP_NET_ADMIN`: large socket buffers (otherwise kernel autotuning is used, which limits throughput on long fat paths).
  - `CAP_NET_RAW`: out-of-band access to out-of-order segments (otherwise lossy paths suffer head-of-line blocking).
- For WireGuard, set explicit `MTU = 1420`; if you have extra encapsulation (PPPoE/VLAN/IPv6), test `1380` or `1360`.

## Internal Fixed Parameters (Not User Configurable)

Fixed in code or adjusted at runtime:
- lane counts (up/down)
- queue delay target and batch sizes
- parity ratio and resequencing timeout
- keepalive interval
- TCP/UDP socket buffers (TCP 4-64MB depending on system memory, UDP 16MB)

## Repository Layout

- `cmd/t2d`: entrypoint
- `internal/client`: client data path
- `internal/server`: server data path
- `internal/tunnel`: per-direction sender/receiver and aggregate rate governor
- `internal/lane`: a single outer TCP connection (handshake, send/receive loops, shards)
- `internal/txq`: shared send queue (fair scheduling, CoDel, express path)
- `internal/reorder`: receiver-side resequencing and de-duplication
- `internal/fec` / `internal/sniff`: parity shards / out-of-band segment access
- `internal/wire`: wire format
- `internal/udpio`: batched UDP I/O (recvmmsg/sendmmsg/GSO/GRO)
- `internal/tcpopt`: outer TCP socket options
- `internal/crypto`: encryption implementation
- `internal/config`: config loading, defaults and built-in tuning
- `bench`: load generator and link emulator

## Related Docs

- `CONFIG_GUIDE_EN.md`: configuration guide
- `CRYPTO_README_EN.md`: encryption guide and troubleshooting
- `DESIGN.md`: data plane design (Chinese)
- `BENCHMARK.md`: benchmarks and how to reproduce them (Chinese)
- `README.md`: Chinese README

## License

MIT
