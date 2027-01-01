//go:build !linux

package udpio

import "net/netip"

func (c *Conn) init(bufferSize int) {
	_ = c.uc.SetReadBuffer(bufferSize)
	_ = c.uc.SetWriteBuffer(bufferSize)
}

// Rx 是单个读协程使用的接收状态，不可并发使用。
type Rx struct {
	c   *Conn
	buf []byte
}

// NewRx 创建接收状态。
func (c *Conn) NewRx() *Rx { return &Rx{c: c, buf: make([]byte, rxSlotSize)} }

// Read 阻塞直到收到一个数据报并调用 fn。
func (r *Rx) Read(fn PacketFunc) (int, error) {
	n, from, err := r.c.uc.ReadFromUDPAddrPort(r.buf)
	if err != nil {
		return 0, err
	}
	fn(&Packet{Data: r.buf[:n], From: netip.AddrPortFrom(from.Addr().Unmap(), from.Port())})
	return 1, nil
}

// Tx 是发送状态，不可并发使用。
type Tx struct{ c *Conn }

// NewTx 创建发送状态。
func (c *Conn) NewTx() *Tx { return &Tx{c: c} }

// Send 把一组数据报发往同一目的地址；to 无效时表示套接字已连接。本平台忽略 from。
func (t *Tx) Send(pkts [][]byte, to netip.AddrPort, _ Local) (int, error) {
	done := 0
	var lastErr error
	for _, p := range pkts {
		var err error
		if to.IsValid() {
			_, err = t.c.uc.WriteToUDPAddrPort(p, to)
		} else {
			_, err = t.c.uc.Write(p)
		}
		if err != nil {
			lastErr = err
			if IsClosed(err) {
				return done, err
			}
			continue
		}
		done++
	}
	return done, lastErr
}
