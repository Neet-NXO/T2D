// Package wire 定义 T2D v2 的线路格式。
//
// 连接建立后双方各发送 32 字节随机盐（见 crypto 包），之后是一串记录：
//
//	记录 = [0 u8][密文长度 u24] [密文 = Seal(帧...)]
//	帧   = [类型 u8][载荷长度 u16][会话 u32][序号 u32] [载荷]
//
// 一条记录可以装多个帧，因此帧头、认证标签和加密调用的成本由多个数据报分摊；
// 会话号与序号也处于加密保护之内。
//
// 链路有损且接收端具备旁路读取能力时，记录会进一步装入带冗余的分片（见 fec 包），
// 分片首字节非 0，可与普通记录在同一条流中混排。
package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	// Version 是协议版本；两端必须一致。
	Version = 2

	// RecordHeader 是记录头长度。
	RecordHeader = 4
	// FrameHeader 是帧头长度。
	FrameHeader = 11
	// MaxPayload 是单帧最大载荷。
	MaxPayload = 65535
	// MaxRecord 是记录密文上限：至少放得下一个最大帧和认证标签。
	MaxRecord = 128 << 10
)

// Kind 是帧类型。
type Kind uint8

const (
	// KindData 是有序数据：接收端按序号恢复顺序后投递。
	KindData Kind = 1
	// KindExpress 是快速数据：到达即投递，只去重不等待。使用独立的序号空间。
	KindExpress Kind = 2
	// KindPing 是保活帧，载荷见 Ping。
	KindPing Kind = 3
	// KindHello / KindHelloAck 是握手帧。
	KindHello    Kind = 4
	KindHelloAck Kind = 5
)

var (
	ErrRecordSize = errors.New("invalid record length")
	ErrTruncated  = errors.New("truncated frame")
)

// PutRecordHeader 写入记录头。
func PutRecordHeader(b []byte, cipherLen int) {
	binary.BigEndian.PutUint32(b, uint32(cipherLen))
}

// ParseRecordHeader 返回密文长度。
func ParseRecordHeader(b []byte) (int, error) {
	n := binary.BigEndian.Uint32(b)
	if n == 0 || n > MaxRecord {
		return 0, fmt.Errorf("%w: %d", ErrRecordSize, n)
	}
	return int(n), nil
}

// AppendFrame 追加一个完整的帧。
func AppendFrame(dst []byte, kind Kind, session, seq uint32, payload []byte) []byte {
	dst = append(dst, byte(kind), byte(len(payload)>>8), byte(len(payload)))
	dst = binary.BigEndian.AppendUint32(dst, session)
	dst = binary.BigEndian.AppendUint32(dst, seq)
	return append(dst, payload...)
}

// Frame 是解析出的帧；Payload 引用输入缓冲。
type Frame struct {
	Kind    Kind
	Session uint32
	Seq     uint32
	Payload []byte
}

// NextFrame 从记录明文中取出下一帧，返回剩余数据。
func NextFrame(b []byte) (f Frame, rest []byte, err error) {
	if len(b) < FrameHeader {
		return f, nil, ErrTruncated
	}
	n := int(binary.BigEndian.Uint16(b[1:]))
	end := FrameHeader + n
	if len(b) < end {
		return f, nil, ErrTruncated
	}
	f.Kind = Kind(b[0])
	f.Session = binary.BigEndian.Uint32(b[3:])
	f.Seq = binary.BigEndian.Uint32(b[7:])
	f.Payload = b[FrameHeader:end:end]
	return f, b[end:], nil
}

// Role 标识一条连接承载的方向。
type Role uint8

const (
	RoleUpstream   Role = 1
	RoleDownstream Role = 2
)

func (r Role) String() string {
	if r == RoleUpstream {
		return "upstream"
	}
	return "downstream"
}

var helloMagic = [4]byte{'T', '2', 'D', '2'}

const (
	helloSize    = 4 + 1 + 1 + 1 + 2 + 16
	helloAckSize = 4 + 1 + 1 + 2
)

// CapEarly 表示本端能够旁路读取乱序到达的 TCP 段，对端可以在有损时启用分片冗余。
const CapEarly uint8 = 1 << 0

// Hello 是客户端在每条连接上发送的第一条记录。
type Hello struct {
	Role     Role
	Caps     uint8
	Lane     uint16
	ClientID [16]byte // 进程启动时随机生成，服务端据此隔离不同客户端的会话
}

// Marshal 编码握手载荷。
func (h *Hello) Marshal() []byte {
	b := make([]byte, 0, helloSize)
	b = append(b, helloMagic[:]...)
	b = append(b, Version, byte(h.Role), h.Caps)
	b = binary.BigEndian.AppendUint16(b, h.Lane)
	return append(b, h.ClientID[:]...)
}

// ParseHello 解码握手载荷。
func ParseHello(b []byte) (*Hello, error) {
	if len(b) < helloSize || [4]byte(b[:4]) != helloMagic {
		return nil, errors.New("not a t2d hello")
	}
	if b[4] != Version {
		return nil, fmt.Errorf("protocol version mismatch: peer=%d local=%d", b[4], Version)
	}
	h := &Hello{Role: Role(b[5]), Caps: b[6], Lane: binary.BigEndian.Uint16(b[7:])}
	copy(h.ClientID[:], b[9:])
	if h.Role != RoleUpstream && h.Role != RoleDownstream {
		return nil, fmt.Errorf("invalid role %d", h.Role)
	}
	return h, nil
}

// HelloAck 是服务端的握手应答。
type HelloAck struct {
	// Lanes 是服务端希望的该方向 lane 数；0 表示由客户端决定。
	// 下行由服务端发送，只有它知道自己能用哪种拥塞控制，因此由它给出建议。
	Lanes uint16
	Caps  uint8
}

// Marshal 编码应答载荷。
func (a *HelloAck) Marshal() []byte {
	b := make([]byte, 0, helloAckSize)
	b = append(b, helloMagic[:]...)
	b = append(b, Version, a.Caps)
	return binary.BigEndian.AppendUint16(b, a.Lanes)
}

// ParseHelloAck 解码应答载荷。
func ParseHelloAck(b []byte) (*HelloAck, error) {
	if len(b) < helloAckSize || [4]byte(b[:4]) != helloMagic {
		return nil, errors.New("not a t2d hello ack")
	}
	if b[4] != Version {
		return nil, fmt.Errorf("protocol version mismatch: peer=%d local=%d", b[4], Version)
	}
	return &HelloAck{Caps: b[5], Lanes: binary.BigEndian.Uint16(b[6:])}, nil
}

const pingSize = 20

// Ping 是保活帧载荷：业务方向上由发送端上报 RTT，反方向上由接收端上报冗余解码情况。
type Ping struct {
	RTTMicros uint32
	Seen      uint32 // 旁路识别出的分片数
	Passed    uint32 // 按序走完的块数
	Late      uint32 // 其中必须等待重传的块数
	Busy      bool   // 本端 CPU 饱和，请对端暂停发送冗余
}

// Marshal 编码保活载荷。
func (p *Ping) Marshal() []byte {
	b := make([]byte, pingSize)
	binary.BigEndian.PutUint32(b[0:], p.RTTMicros)
	binary.BigEndian.PutUint32(b[4:], p.Seen)
	binary.BigEndian.PutUint32(b[8:], p.Passed)
	binary.BigEndian.PutUint32(b[12:], p.Late)
	if p.Busy {
		b[16] = 1
	}
	return b
}

// ParsePing 解码保活载荷。
func ParsePing(b []byte) (p Ping, ok bool) {
	if len(b) < pingSize {
		return p, false
	}
	return Ping{binary.BigEndian.Uint32(b), binary.BigEndian.Uint32(b[4:]), binary.BigEndian.Uint32(b[8:]), binary.BigEndian.Uint32(b[12:]), b[16] != 0}, true
}
