# T2D Configuration Guide

This guide covers only user-facing configuration. Performance-critical tuning is fixed in code.

## 1) Client Configuration

Required fields:
- `mode`: must be `client`
- `listen_addr`: local UDP listen address on the client
- `server_upstream`: upstream TCP endpoint on server side
- `server_downstream`: downstream TCP endpoint on server side
- `upstream_crypto`: upstream encryption config
- `downstream_crypto`: downstream encryption config

Common optional fields:
- `reconnect_interval`
- `reconnect_max_interval`
- `reconnect_jitter_ms`
- `session_timeout`
- `buffer_size`
- `max_packet_size`
- `log_level`

## 2) Server Configuration

Required fields:
- `mode`: must be `server`
- `upstream_port`: upstream TCP listen address (example `:9001`)
- `downstream_port`: downstream TCP listen address (example `:9002`)
- `backend_addr`: backend UDP address (for example `127.0.0.1:51820`)
- `upstream_crypto`: upstream decryption config (must match client upstream encryption)
- `downstream_crypto`: downstream encryption config (must match client downstream decryption)

Common optional fields:
- `reconnect_interval`
- `session_timeout`
- `buffer_size`
- `max_packet_size`
- `log_level`

## 3) Optional Fields

| Field | Default | Meaning |
|---|---|---|
| `reconnect_interval` | 1 | Initial client reconnect delay in seconds, doubled on failure. No effect on the server, which never dials |
| `reconnect_max_interval` | 30 | Maximum client reconnect delay in seconds |
| `reconnect_jitter_ms` | 0 | Random jitter added to the delay |
| `session_timeout` | 300 | Idle UDP session timeout in seconds; the server also uses it to remove offline clients |
| `buffer_size` | 65536 | TCP read buffer per lane and byte limit of the send queue per direction (never below 512KB internally, raised to about 20ms worth of data at high rates). The 4MB in the templates suits almost every deployment |
| `max_packet_size` | 65536 | Largest UDP packet accepted locally. Larger packets are dropped with a warning instead of being truncated and forwarded |
| `log_level` | info | `debug` / `info` / `warn` / `error` |

## 4) Deployment Priorities

### Upstream/Downstream split
- Configure `server_upstream` and `server_downstream` separately.
- Listen on separate `upstream_port` and `downstream_port`.

### Split encryption
- Configure `upstream_crypto` and `downstream_crypto` independently.
- Different algorithms/passwords per direction are supported.
- Client and server must match on the same direction.

### IPv4/IPv6 directional isolation
- You can run upstream on IPv4 and downstream on IPv6.
- You can also route each direction via different ISPs or policy routes.

## 5) Minimal Examples

Use repository examples directly:
- `client_config.json`
- `server_config.json`

## 6) Fixed Internal Parameters

The following are not user-configurable:
- lane counts
- queue delay target and batch sizes
- parity ratio and resequencing timeout
- keepalive interval
- TCP/UDP socket buffers

Tuning fields left over in old configuration files are ignored.

## 7) WireGuard Recommendation

Use explicit MTU:
```ini
MTU = 1420
```

If extra encapsulation exists (PPPoE/VLAN/IPv6), test `1380` or `1360`.

## 8) Basic Troubleshooting Checklist

- Cannot connect: verify both upstream and downstream ports are reachable.
- Only one-way traffic works: check downstream endpoint/port reachability first.
- Handshake then disconnect: verify direction-matched crypto settings.
- `handshake rejected`: `type` or `password` differs between the two ends for that direction.
- `legacy T2D protocol v1`: the peer runs an old version, upgrade both ends.
- `lane on the ... port`: `server_upstream` and `server_downstream` are swapped.
- `BBR is unavailable`: run `modprobe tcp_bbr` (on the host when using containers).
- High latency on lossy paths: make sure the **receiving** end has `CAP_NET_RAW` (client for downstream, server for upstream). Ports rewritten by a local `iptables REDIRECT/DNAT` rule cannot be matched and also fall back to the plain mode.
- Runtime state: `[STATS]` lines are printed every 60 seconds and on exit. `retrans` is outer retransmitted/sent segments, `aqm_drop` deliberate drops, `skipped` packets given up after the resequencing timeout.
- Throughput instability: avoid mixed test variables in one run.
