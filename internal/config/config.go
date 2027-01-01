package config

import (
	"encoding/json"
	"fmt"
	"os"
)

// CryptoConfig 加密配置
type CryptoConfig struct {
	Type     string `json:"type"`               // 加密类型
	Password string `json:"password,omitempty"` // 密码（可选）
}

// Config 配置文件结构。
//
// 这里只有用户需要关心的部署参数；性能参数全部固定在 tuning.go 中，
// 配置文件里即使出现旧的调优字段也会被忽略。
type Config struct {
	Mode                 string       `json:"mode"`                   // "client" or "server"
	ListenAddr           string       `json:"listen_addr"`            // 客户端UDP监听地址
	ServerUpstream       string       `json:"server_upstream"`        // 服务器上行地址 (客户端用)
	ServerDownstream     string       `json:"server_downstream"`      // 服务器下行地址 (客户端用)
	UpstreamPort         string       `json:"upstream_port"`          // 服务端上行监听端口
	DownstreamPort       string       `json:"downstream_port"`        // 服务端下行监听端口
	BackendAddr          string       `json:"backend_addr"`           // 服务端后端UDP地址
	ReconnectInterval    int          `json:"reconnect_interval"`     // TCP重连初始间隔（秒）
	ReconnectMaxInterval int          `json:"reconnect_max_interval"` // TCP最大重连间隔（秒）
	ReconnectJitterMs    int          `json:"reconnect_jitter_ms"`    // TCP重连抖动（毫秒）
	SessionTimeout       int          `json:"session_timeout"`        // UDP会话超时（秒）
	BufferSize           int          `json:"buffer_size"`            // 每条 lane 的 TCP 读缓冲，同时是每方向发送队列的字节上限
	MaxPacketSize        int          `json:"max_packet_size"`        // 本端接受的最大UDP包
	LogLevel             string       `json:"log_level"`              // 日志级别 debug/info/warn/error
	UpstreamCrypto       CryptoConfig `json:"upstream_crypto"`        // 上行加密配置
	DownstreamCrypto     CryptoConfig `json:"downstream_crypto"`      // 下行加密配置
}

// Load 加载配置文件
func Load(filename string) (*Config, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, fmt.Errorf("read config file: %w", err)
	}

	var config Config
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	// 设置默认值
	setDefaults(&config)

	return &config, nil
}

// setDefaults 设置默认值
func setDefaults(config *Config) {
	if config.ReconnectInterval <= 0 {
		config.ReconnectInterval = 1
	}
	if config.ReconnectMaxInterval <= 0 {
		config.ReconnectMaxInterval = 30
	}
	if config.ReconnectMaxInterval < config.ReconnectInterval {
		config.ReconnectMaxInterval = config.ReconnectInterval
	}
	if config.ReconnectJitterMs < 0 {
		config.ReconnectJitterMs = 0
	}
	if config.SessionTimeout <= 0 {
		config.SessionTimeout = 300
	}
	if config.BufferSize <= 0 {
		config.BufferSize = 65536
	}
	if config.MaxPacketSize <= 0 {
		config.MaxPacketSize = 65536
	}
	if config.LogLevel == "" {
		config.LogLevel = "info"
	}
	// 设置加密默认值
	if config.UpstreamCrypto.Type == "" {
		config.UpstreamCrypto.Type = "none"
	}
	if config.DownstreamCrypto.Type == "" {
		config.DownstreamCrypto.Type = "none"
	}
}

// IsClient 判断是否为客户端模式
func (c *Config) IsClient() bool {
	return c.Mode == "client"
}

// IsServer 判断是否为服务端模式
func (c *Config) IsServer() bool {
	return c.Mode == "server"
}
