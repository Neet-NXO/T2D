# T2D 配置指南

本文档只讲用户需要配置的内容。性能参数已经在代码内固定。

## 一、客户端配置

必填字段：
- `mode`: 固定为 `client`
- `listen_addr`: 客户端本地 UDP 监听地址（例如 WireGuard Endpoint 指向这里）
- `server_upstream`: 服务端上行 TCP 地址
- `server_downstream`: 服务端下行 TCP 地址
- `upstream_crypto`: 上行加密配置
- `downstream_crypto`: 下行加密配置

常用可选字段：
- `reconnect_interval`
- `reconnect_max_interval`
- `reconnect_jitter_ms`
- `session_timeout`
- `buffer_size`
- `max_packet_size`
- `log_level`

## 二、服务端配置

必填字段：
- `mode`: 固定为 `server`
- `upstream_port`: 上行 TCP 监听地址（示例 `:9001`）
- `downstream_port`: 下行 TCP 监听地址（示例 `:9002`）
- `backend_addr`: 后端 UDP 地址（例如 `127.0.0.1:51820`）
- `upstream_crypto`: 上行解密配置（需与客户端上行加密一致）
- `downstream_crypto`: 下行加密配置（需与客户端下行解密一致）

常用可选字段：
- `reconnect_interval`
- `session_timeout`
- `buffer_size`
- `max_packet_size`
- `log_level`

## 三、可选字段说明

| 字段 | 默认值 | 含义 |
|---|---|---|
| `reconnect_interval` | 1 | 客户端重连初始间隔（秒），失败后翻倍。服务端不主动连接，此项无作用 |
| `reconnect_max_interval` | 30 | 客户端重连最大间隔（秒） |
| `reconnect_jitter_ms` | 0 | 客户端重连随机抖动（毫秒） |
| `session_timeout` | 300 | UDP 会话空闲超时（秒）；服务端也用它清理离线客户端 |
| `buffer_size` | 65536 | 每条 lane 的 TCP 读缓冲，同时是每个方向发送队列的字节上限（内部不低于 512KB，高速时按约 20ms 的数据量自动放宽）。模板中的 4MB 适合绝大多数场景 |
| `max_packet_size` | 65536 | 本端接受的最大 UDP 包。超过的包会被丢弃并告警，而不是截断后继续转发 |
| `log_level` | info | `debug` / `info` / `warn` / `error` |

## 四、重点部署策略

### 1) 上下行分流
- `server_upstream` 和 `server_downstream` 必须分开配置。
- `upstream_port` 和 `downstream_port` 必须分开监听。

### 2) 分离式加密
- `upstream_crypto` 和 `downstream_crypto` 独立配置。
- 可以不同算法、不同密码，不需要强制一致。
- 但同一方向的客户端/服务端必须一致。

### 3) IPv4/IPv6 上下隔离
- 可将上行地址配置为 IPv4，下行地址配置为 IPv6，反之亦然。
- 也可按方向分别接入不同运营商或不同策略路由。

例如上行只走 IPv4、下行只走 IPv6：

```json
"upstream_port": "0.0.0.0:9001",
"downstream_port": "[::]:9002"
```

```json
"server_upstream": "203.0.113.10:9001",
"server_downstream": "[2001:db8::10]:9002"
```

地址写法说明：
- IPv6 地址必须带方括号；链路本地地址需要带网卡名，例如 `[fe80::1%eth0]:9001`。
- `upstream_port` / `downstream_port`：`:9001` 同时接受 IPv4 与 IPv6，`0.0.0.0:9001` 仅 IPv4，`[::]:9001` 仅 IPv6。
- `listen_addr`：`:51820` 与 `[::]:51820` 同时接受 IPv4 与 IPv6，`0.0.0.0:51820` 仅 IPv4。监听通配地址时，回包总是从对端访问的那个地址发出，适用于有多个 IPv6 地址的主机。
- 使用域名且同时有两种地址时，优先使用首选地址族（通常是 IPv6），1.5 秒内没有响应则改用另一种。需要严格指定时，请直接写 IP 地址，或使用只有一种记录的域名。

## 五、最小配置示例

请直接参考仓库文件：
- `client_config.json`
- `server_config.json`

## 六、固定内置参数（不支持用户配置）

以下参数由程序内部固定：
- lane 数量
- 队列时延目标、批处理大小
- 冗余比例、重排等待时间
- 保活间隔
- TCP/UDP socket buffer

旧配置文件中残留的调优字段会被忽略，不影响启动。

## 七、WireGuard 建议

建议显式配置：
```ini
MTU = 1420
```

如果存在 PPPoE/VLAN/IPv6 叠加，可尝试 `1380` 或 `1360`。T2D 的外层是 TCP，隧道走 IPv6 本身不需要调小 MTU。

## 八、基础排障清单

- 连接不上：先检查上下行端口是否都放通。
- 只能单向通信：优先检查 `server_downstream` / `downstream_port` 可达性。
- 握手后掉线：检查两端同方向加密配置是否完全一致。
- 日志出现 `handshake rejected`：两端同方向的 `type` 或 `password` 不一致。
- 日志出现 `legacy T2D protocol v1`：对端还是旧版，请两端一起升级。
- 日志出现 `lane on the ... port`：`server_upstream` 与 `server_downstream` 填反了。
- 日志出现 `BBR is unavailable`：执行 `modprobe tcp_bbr`；容器内需在宿主机执行。
- 有损链路上时延偏高：确认**接收数据的一端**具有 `CAP_NET_RAW`（下行看客户端，上行看服务端）。若端口经过本机 `iptables REDIRECT/DNAT` 转换，旁路读取无法匹配，也会退回普通模式。
- 查看运行状态：每 60 秒及退出时输出 `[STATS]`，其中 `retrans` 为外层重传/发送段数，`aqm_drop` 为主动丢弃，`skipped` 为等待超时跳过的包。
- 性能波动：确认测试时没有混合多个网络变量（延迟、丢包、限速同时变化）。
