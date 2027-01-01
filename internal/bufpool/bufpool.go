// Package bufpool 提供按大小分级、带引用计数的缓冲块。
//
// 一条记录解密后可能包含多个数据报，它们各自的投递时刻不同（有的立即投递，有的等待重排），
// 引用计数让这些数据报可以零拷贝地共享同一块内存，最后一个使用者负责归还。
package bufpool

import (
	"sync"
	"sync/atomic"
)

var classes = [...]int{2 << 10, 18 << 10, 72 << 10, 260 << 10}

var pools [len(classes)]sync.Pool

func init() {
	for i := range pools {
		size := classes[i]
		class := int8(i)
		pools[i].New = func() any { return &Chunk{buf: make([]byte, size), class: class} }
	}
}

// Chunk 是一块可复用内存。
type Chunk struct {
	buf   []byte
	refs  atomic.Int32
	class int8
}

// Get 返回容量不小于 n 的缓冲块，初始引用计数为 1。
func Get(n int) *Chunk {
	for i, size := range classes {
		if n <= size {
			c := pools[i].Get().(*Chunk)
			c.refs.Store(1)
			return c
		}
	}
	c := &Chunk{buf: make([]byte, n), class: -1}
	c.refs.Store(1)
	return c
}

// Bytes 返回整块底层内存。
func (c *Chunk) Bytes() []byte { return c.buf }

// Retain 增加 n 个引用。
func (c *Chunk) Retain(n int) { c.refs.Add(int32(n)) }

// Shared 报告除调用方外是否还有其它持有者。
func (c *Chunk) Shared() bool { return c.refs.Load() > 1 }

// Release 释放一个引用；计数归零后缓冲块被回收，调用方不得再访问其内容。
func (c *Chunk) Release() {
	switch r := c.refs.Add(-1); {
	case r > 0:
	case r == 0:
		if c.class >= 0 {
			pools[c.class].Put(c)
		}
	default:
		panic("bufpool: chunk released twice")
	}
}
