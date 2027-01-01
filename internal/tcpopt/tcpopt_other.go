//go:build !linux

package tcpopt

import (
	"errors"
	"syscall"
)

// Control 在非 Linux 平台上不做任何设置。
func Control(int) func(network, address string, c syscall.RawConn) error { return nil }

// Apply 在非 Linux 平台上无操作。
func Apply(syscall.Conn) {}

// Congestion 返回空串：未知。
func Congestion(syscall.RawConn) string { return "" }

// LossTolerant 报告本机能否为外层连接启用 BBR。
func LossTolerant() bool { return false }

// SetUnsentLimit 在非 Linux 平台上无操作。
func SetUnsentLimit(syscall.RawConn, int) {}

// SetReceiveBuffer 在非 Linux 平台上无操作。
func SetReceiveBuffer(syscall.RawConn, int) bool { return false }

// Unread 在非 Linux 平台上不可用。
func Unread(syscall.RawConn) int { return 0 }

// SetPacing 在非 Linux 平台上无操作。
func SetPacing(syscall.RawConn, uint64) {}

// Query 在非 Linux 平台上不可用。
func Query(syscall.RawConn) (Info, bool) { return Info{}, false }

// WaitWritable 在非 Linux 平台上由随后的 Write 自行阻塞。
func WaitWritable(syscall.RawConn) error { return nil }

// CanAlign 报告本平台能否保证写入从新的 TCP 段开始。
const CanAlign = false

// WriteAligned 在非 Linux 平台上不可用。
func WriteAligned(syscall.RawConn, []byte) (int, error) {
	return 0, errors.New("tcpopt: segment alignment unsupported")
}

// InStartup 在本平台始终返回 false。
func InStartup(syscall.RawConn) bool { return false }
