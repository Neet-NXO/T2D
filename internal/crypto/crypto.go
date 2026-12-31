// Package crypto 实现按方向、按连接独立的记录加密。
//
// 每条 TCP 连接在握手时由双方各出 32 字节随机盐，与配置密码一起经 HKDF 派生出该连接、
// 该方向专用的子密钥，nonce 为单调计数器。与“静态密钥 + 每包随机 nonce”相比：
//   - 不再需要每包生成并传输 nonce（省 12~24 字节/包和一次随机数调用）；
//   - 消除了 96 位随机 nonce 在高包速下的碰撞风险（AES-GCM 静态密钥约 2^32 包即越过安全界）；
//   - 录制的旧连接无法重放，因为对端的盐每次都不同。
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"

	"golang.org/x/crypto/chacha20poly1305"
)

// CipherType 加密类型
type CipherType string

const (
	CipherAES256GCM         CipherType = "aes-256-gcm"
	CipherAES128GCM         CipherType = "aes-128-gcm"
	CipherChaCha20Poly1305  CipherType = "chacha20-poly1305"
	CipherXChaCha20Poly1305 CipherType = "xchacha20-poly1305"
	CipherNone              CipherType = "none"
	CipherXOR               CipherType = "xor"
)

// SaltSize 是握手时每一侧贡献的随机盐长度。
const SaltSize = 32

// ErrAuth 表示记录认证失败：密码/算法不一致，或数据被篡改。
var ErrAuth = errors.New("message authentication failed")

// Config 加密配置
type Config struct {
	Type     CipherType `json:"type"`
	Password string     `json:"password,omitempty"`
}

// Suite 是一个方向的加密方案，可安全地并发派生会话密钥。
type Suite struct {
	typ     CipherType
	keySize int
	secret  [32]byte
}

// NewSuite 校验配置并创建加密方案。
func NewSuite(cfg Config) (*Suite, error) {
	s := &Suite{typ: cfg.Type}
	switch cfg.Type {
	case CipherNone, CipherXOR:
		return s, nil
	case CipherAES128GCM:
		s.keySize = 16
	case CipherAES256GCM, CipherChaCha20Poly1305, CipherXChaCha20Poly1305:
		s.keySize = 32
	default:
		return nil, fmt.Errorf("unsupported cipher type: %s", cfg.Type)
	}
	if cfg.Password == "" {
		return nil, fmt.Errorf("password required for %s", cfg.Type)
	}
	s.secret = sha256.Sum256([]byte(cfg.Password))
	return s, nil
}

// Type 返回算法名。
func (s *Suite) Type() CipherType { return s.typ }

// Authenticated 报告该方案是否具备认证能力。
func (s *Suite) Authenticated() bool { return s.keySize > 0 }

// Session 由连接双方的盐派生一个单向记录加密器；label 区分用途与方向。
func (s *Suite) Session(salt []byte, label string) (*Cipher, error) {
	c := &Cipher{typ: s.typ}
	if s.keySize == 0 {
		return c, nil
	}
	key, err := hkdf.Key(sha256.New, s.secret[:], salt, "t2d/2 "+string(s.typ)+" "+label, s.keySize)
	if err != nil {
		return nil, err
	}
	switch s.typ {
	case CipherAES128GCM, CipherAES256GCM:
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		c.aead, err = cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
	case CipherChaCha20Poly1305:
		c.aead, err = chacha20poly1305.New(key)
	case CipherXChaCha20Poly1305:
		c.aead, err = chacha20poly1305.NewX(key)
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// ShardKey 派生分片校验和的初值，使无关数据和其它连接的分片不会被误识别。
func (s *Suite) ShardKey(salt []byte, label string) (uint32, error) {
	b, err := hkdf.Key(sha256.New, s.secret[:], salt, "t2d/2 shard "+label, 4)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(b), nil
}

// Nonce 是构造 nonce 用的可复用缓冲，每个协程各持一份。
type Nonce [chacha20poly1305.NonceSizeX]byte

// Cipher 加密或解密一条连接上单个方向的记录流，nonce 即记录序号。
// 除 OpenAt 外都不可并发使用。
type Cipher struct {
	typ   CipherType
	aead  cipher.AEAD
	nonce Nonce
	seq   uint64
}

// Overhead 返回每条记录的加密开销（字节）。
func (c *Cipher) Overhead() int {
	if c.aead == nil {
		return 0
	}
	return c.aead.Overhead()
}

// Seq 返回下一条记录的序号。
func (c *Cipher) Seq() uint64 { return c.seq }

// SetSeq 设置下一条记录的序号；仅用于解密端跳过已由其它路径处理的记录。
func (c *Cipher) SetSeq(seq uint64) { c.seq = seq }

func (c *Cipher) at(buf *Nonce, seq uint64) []byte {
	n := buf[:c.aead.NonceSize()]
	binary.BigEndian.PutUint64(n[len(n)-8:], seq)
	return n
}

// SealInPlace 原地加密 buf[off:]，并把认证标签追加到末尾；buf[:off] 作为附加认证数据。
// buf 必须预留 Overhead() 字节的剩余容量。
func (c *Cipher) SealInPlace(buf []byte, off int) []byte {
	seq := c.seq
	c.seq++
	switch {
	case c.aead != nil:
		if cap(buf)-len(buf) < c.aead.Overhead() {
			panic("crypto: SealInPlace needs spare capacity")
		}
		sealed := c.aead.Seal(buf[off:off], c.at(&c.nonce, seq), buf[off:], buf[:off])
		return buf[:off+len(sealed)]
	case c.typ == CipherXOR:
		xorAA(buf[off:], buf[off:])
	}
	return buf
}

// Open 解密下一条记录 src 写入 dst（dst 长度需不小于明文长度），返回明文。
func (c *Cipher) Open(dst, src, ad []byte) ([]byte, error) {
	seq := c.seq
	c.seq++
	return c.OpenAt(&c.nonce, seq, dst, src, ad)
}

// OpenAt 解密指定序号的记录，不改变内部状态；只要各协程使用各自的 Nonce 就可以并发调用。
func (c *Cipher) OpenAt(nonce *Nonce, seq uint64, dst, src, ad []byte) ([]byte, error) {
	switch {
	case c.aead != nil:
		out, err := c.aead.Open(dst[:0], c.at(nonce, seq), src, ad)
		if err != nil {
			return nil, ErrAuth
		}
		return out, nil
	case c.typ == CipherXOR:
		xorAA(dst[:len(src)], src)
	default:
		copy(dst, src)
	}
	return dst[:len(src)], nil
}

var pattern = func() (p [256]byte) {
	for i := range p {
		p[i] = 0xAA
	}
	return
}()

// xorAA 是 "xor" 混淆模式：与固定字节异或，仅用于打散特征，不提供任何安全性。
func xorAA(dst, src []byte) {
	for len(src) > 0 {
		n := subtle.XORBytes(dst, src, pattern[:])
		dst, src = dst[n:], src[n:]
	}
}
