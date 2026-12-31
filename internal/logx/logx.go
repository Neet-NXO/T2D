// Package logx 是带级别与限频的极简日志。
//
// 数据面上的错误往往成千上万条同时出现，直接打印会让日志 I/O 成为新的瓶颈，
// 因此热路径必须使用 Limiter。
package logx

import (
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"time"
)

// Level 日志级别。
type Level int32

const (
	Debug Level = iota
	Info
	Warn
	Error
)

var current atomic.Int32

func init() { current.Store(int32(Info)) }

// SetLevel 按名称设置日志级别，未知名称按 info 处理并返回 false。
func SetLevel(name string) bool {
	l, ok := map[string]Level{"debug": Debug, "info": Info, "": Info, "warn": Warn, "warning": Warn, "error": Error}[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		l = Info
	}
	current.Store(int32(l))
	return ok
}

// Enabled 报告该级别是否会输出。
func Enabled(l Level) bool { return int32(l) >= current.Load() }

func output(l Level, tag, format string, args ...any) {
	if Enabled(l) {
		log.Print(tag, fmt.Sprintf(format, args...))
	}
}

func Debugf(format string, args ...any) { output(Debug, "[DEBUG] ", format, args...) }
func Infof(format string, args ...any)  { output(Info, "[INFO] ", format, args...) }
func Warnf(format string, args ...any)  { output(Warn, "[WARN] ", format, args...) }
func Errorf(format string, args ...any) { output(Error, "[ERROR] ", format, args...) }

// Limiter 把同类日志限制为每 5 秒最多一条，并报告被合并的条数。零值可用。
type Limiter struct {
	next       atomic.Int64
	suppressed atomic.Uint64
}

// Warnf 限频输出告警。
func (l *Limiter) Warnf(format string, args ...any) {
	now := time.Now().UnixNano()
	next := l.next.Load()
	if now < next || !l.next.CompareAndSwap(next, now+int64(5*time.Second)) {
		l.suppressed.Add(1)
		return
	}
	if n := l.suppressed.Swap(0); n > 0 {
		format += fmt.Sprintf("（另有 %d 条同类日志已合并）", n)
	}
	Warnf(format, args...)
}
