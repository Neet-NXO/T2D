//go:build !linux

package sniff

import "errors"

// Supported 在非 Linux 平台上始终为 false。
func Supported() bool { return false }

// Attach 在非 Linux 平台上始终失败。
func Attach(Flow, Handler) (func(), error) {
	return nil, errors.New("sniff: unsupported platform")
}
