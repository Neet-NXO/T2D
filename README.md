# T2D

T2D 是一个面向 UDP 业务（典型场景是 WireGuard）的 `UDP in TCP` 转发器，专门为公网丢包、高时延链路设计。

> 当前线路协议为 v2，与旧版（v1）不互通：**客户端和服务端必须一起升级**。配置文件无需任何改动。

它的核心不是“把 UDP 套进 TCP”这么简单，而是把数据面拆成两条独立链路：
- 上行链路：客户端 UDP -> 客户端上行 TCP -> 服务端 -> 后端 UDP
- 下行链路：后端 UDP -> 服务端下行 TCP -> 客户端 -> 客户端 UDP

这使得 T2D 在链路治理、加密策略和 IP 规划上有明确的可控边界。

## 设计重点

- 上下行分流：上行和下行是两条独立 TCP 通道，独立重连、独立 lane、独立控制帧。
- 分离式加密：`upstream_crypto` 和 `downstream_crypto` 完全独立，可不同算法、不同密码。
- IPv4/IPv6 上下隔离：上行地址与下行地址分开配置，可按方向拆分到 IPv4/IPv6 或不同网络路径。
- 多 lane 数据面：默认上/下行各 5 lane。单个会话（例如一个 WireGuard 接口）即可同时使用全部 lane，lane 只在真正能发送时才取数据，卡住的 lane 不会拖累其它 lane。
- 抗丢包：外层使用 BBR；有损时自动附加前向纠错，并绕过内核按序队列提前取得已到达的数据，消除 TCP-in-TCP 的队头阻塞。
- 低时延：链路没有跑满时增加不到 1ms；跑满时由隧道主动清空瓶颈处的排队，小包的中位时延通常只多 1～2ms。队列有界并由 CoDel 管理，内层 TCP（BBR/CUBIC）能得到真实的拥塞信号。
- 会话一致性：接收端按序号恢复会话内顺序并去重；每个客户端进程的会话相互隔离，一个服务端可同时服务多个客户端。
- 参数稳态：性能关键参数固定在代码内，避免“手调参数后性能随机波动”。

## 程序特点（结合实现）

### 1) 上下行是两条真正独立的数据路径
客户端同时维护：
- 上行目标：`server_upstream`
- 下行目标：`server_downstream`

服务端同时监听：
- 上行端口：`upstream_port`
- 下行端口：`downstream_port`

这不是同一连接上的逻辑复用，而是物理分离的 TCP 通道。

### 2) 分离式加密是“一方向一策略”
- 上行：客户端加密 -> 服务端解密（`upstream_crypto`）
- 下行：服务端加密 -> 客户端解密（`downstream_crypto`）

你可以配置为：
- 上行 `aes-256-gcm`，下行 `xchacha20-poly1305`
- 或上行加密、下行 `none`
- 或两边都同算法但不同密码

只要两端同方向配置一致即可。

### 3) IPv4/IPv6 可按方向隔离部署
因为上下行地址完全分离，你可以做：
- 上行走 IPv4 公网地址
- 下行走 IPv6 地址

同样也可以上下行分别走不同 IDC 出口、不同运营商或不同策略路由。

IPv6 在所有位置都可用：本地监听、上下行隧道、后端地址，以及隧道内的业务流量；纠错与旁路读取在 IPv6 上同样有效。监听地址的写法决定接受哪种地址族，从而保证隔离是严格的：

| 写法 | 接受的连接 |
|---|---|
| `:9001` | IPv4 与 IPv6 |
| `0.0.0.0:9001` | 仅 IPv4 |
| `[::]:9001` | 仅 IPv6 |

IPv6 地址必须带方括号，例如 `[2001:db8::1]:9001`。细节见 `CONFIG_GUIDE.md`。

### 4) 各类“套娃”问题的处理

| 问题 | 处理方式 |
|---|---|
| TCP in TCP：一个段丢失，后续数据全部等待重传 | 有损时把数据切成与 TCP 段对齐的分片并附加冗余，旁路读取已到达的段直接还原 |
| TCP in TCP：内层看不到丢包，窗口无限膨胀 | 有界队列 + CoDel 主动给出拥塞信号 |
| TCP in TCP：外层随机丢包降速、RTO 指数退避 | 每条连接单独启用 BBR，RTO 上限 1 秒 |
| TCP in UDP（WireGuard 内的 TCP）：多路径乱序被误判为丢包 | 会话级重排，缺口最多等待约 3 个 RTT |
| UDP in UDP（WireGuard 内的语音/游戏）：偶发卡顿 | 小包快速通道，到达即投递，有损时自动冗余 |

原理与取舍见 `DESIGN.md`，实测数据见 `BENCHMARK.md`。

补充：客户端会话键使用 `netip.AddrPort` 且对地址做 `Unmap` 归一化，避免 IPv4 与 IPv4-mapped IPv6 表示差异带来的重复会话。

## 快速开始

### 1. 构建
```bash
go build -o build/t2d ./cmd/t2d
```

### 2. 启动服务端
```bash
./build/t2d -config server_config.json
```

### 3. 启动客户端
```bash
./build/t2d -config client_config.json
```

## 最小配置

### 客户端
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

### 服务端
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

## 生产部署建议

- 把上下行端口分开做 ACL、限速、审计。
- 把上下行地址分开做路由，必要时使用不同 IP 协议族（IPv4/IPv6）。
- 生产环境避免 `none` / `xor`。
- 确保内核提供 BBR（`modprobe tcp_bbr`）。T2D 会为自己的连接单独启用，无需修改系统默认算法；没有 BBR 时会退回 16 条 CUBIC lane 并打印告警，有损链路上的吞吐会明显下降。
- 建议以 root 运行，或授予 `CAP_NET_ADMIN` 和 `CAP_NET_RAW`。缺少时仍可正常工作，只是性能退化：
  - `CAP_NET_ADMIN`：使用大容量套接字缓冲（否则由内核自动调优，长距离高带宽链路的吞吐会受限）。
  - `CAP_NET_RAW`：旁路读取乱序段（否则有损链路上存在队头阻塞）。
- WireGuard 建议显式设置 `MTU = 1420`；若叠加 PPPoE/VLAN/IPv6，可试 `1380` 或 `1360`。

## 内置固定参数（不开放配置）

以下参数由代码固定或在运行时自动调节：
- 上/下行 lane 数量
- 队列时延目标、批处理大小
- 冗余比例、重排等待时间
- 保活间隔
- TCP/UDP socket buffer（TCP 按机器内存取 4～64MB，UDP 为 16MB）

## 目录结构

- `cmd/t2d`: 程序入口
- `internal/client`: 客户端数据面
- `internal/server`: 服务端数据面
- `internal/tunnel`: 单方向的收发端、聚合速率调节
- `internal/lane`: 单条外层 TCP 连接（握手、收发循环、分片）
- `internal/txq`: 共享发送队列（公平调度、CoDel、快速通道）
- `internal/reorder`: 接收端重排与去重
- `internal/fec` / `internal/sniff`: 纠错分片 / 旁路读取
- `internal/wire`: 线路格式
- `internal/udpio`: 批量 UDP 收发（recvmmsg/sendmmsg/GSO/GRO）
- `internal/tcpopt`: 外层 TCP 内核参数
- `internal/crypto`: 加密实现
- `internal/config`: 配置加载、默认值与内置参数
- `bench`: 压测工具与链路仿真

## 相关文档

- `CONFIG_GUIDE.md`: 配置项说明
- `CRYPTO_README.md`: 加密配置与排障
- `DESIGN.md`: 数据面设计说明
- `BENCHMARK.md`: 性能对照与复现方法
- `README_EN.md`: English README

## 许可证

MIT
