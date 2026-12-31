package tunnel

import (
	"errors"
	"io"
	"net"
	"os"
)

// firstCause 从收发两个循环的错误中挑出真正的起因：一侧出错后会主动关闭连接，
// 另一侧随之得到的 net.ErrClosed 没有诊断价值。
func firstCause(errs ...error) error {
	var fallback error
	for _, err := range errs {
		if err == nil {
			continue
		}
		if !errors.Is(err, net.ErrClosed) {
			return err
		}
		fallback = err
	}
	return fallback
}

// Describe 把连接结束原因转成便于排障的文字。
func Describe(err error) string {
	switch {
	case err == nil || errors.Is(err, net.ErrClosed):
		return "closed locally"
	case errors.Is(err, io.EOF):
		return "closed by peer"
	case errors.Is(err, os.ErrDeadlineExceeded):
		return "peer timed out (no data or keepalive)"
	default:
		return err.Error()
	}
}
