# T2D 加密说明

T2D 的加密是按方向独立配置的：
- 上行方向使用 `upstream_crypto`
- 下行方向使用 `downstream_crypto`

这两个方向可以使用不同算法、不同密码。

## 支持的加密类型

- `aes-256-gcm`
- `aes-128-gcm`
- `chacha20-poly1305`
- `xchacha20-poly1305`
- `none`
- `xor`

## 密码规则

- `none` / `xor`：密码可省略。
- 其余算法：必须提供 `password`。
- 同一方向上，客户端与服务端必须完全一致（类型+密码）。

## 方向匹配规则

- 客户端 `upstream_crypto` <-> 服务端 `upstream_crypto`
- 客户端 `downstream_crypto` <-> 服务端 `downstream_crypto`

只要同方向匹配即可，不要求上下行必须用同一个算法。

## 常见配置示例

### 示例 1：上下行都用 AES-256-GCM

```json
"upstream_crypto": {
  "type": "aes-256-gcm",
  "password": "upstream-strong-pass"
},
"downstream_crypto": {
  "type": "aes-256-gcm",
  "password": "downstream-strong-pass"
}
```

### 示例 2：上下行使用不同算法

```json
"upstream_crypto": {
  "type": "aes-128-gcm",
  "password": "upstream-pass"
},
"downstream_crypto": {
  "type": "xchacha20-poly1305",
  "password": "downstream-pass"
}
```

### 示例 3：测试环境关闭加密

```json
"upstream_crypto": {"type": "none"},
"downstream_crypto": {"type": "none"}
```

## 算法选择建议

- 高安全优先：`aes-256-gcm` / `xchacha20-poly1305`
- 性能与兼容平衡：`aes-128-gcm` / `chacha20-poly1305`
- 调试：`none`
- `xor` 仅是简单混淆，不是安全加密

## 说明（实现层面）

- 每条 TCP 连接建立时双方各出 32 字节随机盐，与配置的密码一起经 HKDF-SHA256 派生出该连接、该方向专用的子密钥；nonce 为单调计数器，不在线路上传输。
  - 旧版使用固定密钥加每包随机 nonce。AES-GCM 的 96 位随机 nonce 约在 2^32 个包后越过安全界，百万包每秒时只需一个多小时。
  - 对端的盐每次不同，录制的旧连接无法重放。
- 多个数据报合并为一条记录加密，会话号与序号也在加密保护之内。
- 每个方向的加密/解密独立执行，不共享状态。
- 密码到主密钥仍是单次 SHA-256，没有做慢哈希，请使用足够长的随机密码（例如 `openssl rand -base64 32`）。
- 程序会在创建加密器时校验必填密码，缺失会直接报错并退出。

## 常见错误与处理

- 报错 `unsupported cipher type`：算法名拼写错误。
- 报错 `password required`：选择了需要密码的算法但未配置密码。
- 日志出现 `handshake rejected` / `handshake failed`：同方向密码或算法不一致。配置不一致会在建连时直接报错，不会等到传数据时才失败。
- 单向正常、反向失败：优先核对下行方向配置是否对齐。
