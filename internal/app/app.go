package app

import (
	"fmt"

	"t2d/internal/client"
	"t2d/internal/config"
	"t2d/internal/logx"
	"t2d/internal/server"
)

// App 应用程序接口
type App interface {
	Start() error
	Stop() error
}

// New 根据配置创建应用实例
func New(cfg *config.Config) (App, error) {
	if !logx.SetLevel(cfg.LogLevel) {
		logx.Warnf("Unknown log_level %q, using info", cfg.LogLevel)
	}
	switch {
	case cfg.IsClient():
		return client.New(cfg)
	case cfg.IsServer():
		return server.New(cfg)
	default:
		return nil, fmt.Errorf("invalid mode: %s, must be 'client' or 'server'", cfg.Mode)
	}
}
