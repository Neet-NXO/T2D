package crypto

import (
	"bytes"
	"errors"
	"testing"
)

var all = []Config{
	{Type: CipherNone},
	{Type: CipherXOR},
	{Type: CipherAES128GCM, Password: "test-password"},
	{Type: CipherAES256GCM, Password: "test-password"},
	{Type: CipherChaCha20Poly1305, Password: "test-password"},
	{Type: CipherXChaCha20Poly1305, Password: "test-password"},
}

func session(t testing.TB, cfg Config, salt, label string) *Cipher {
	t.Helper()
	s, err := NewSuite(cfg)
	if err != nil {
		t.Fatalf("%s: %v", cfg.Type, err)
	}
	c, err := s.Session([]byte(salt), label)
	if err != nil {
		t.Fatalf("%s: %v", cfg.Type, err)
	}
	return c
}

func seal(c *Cipher, header, plain []byte) []byte {
	buf := make([]byte, 0, len(header)+len(plain)+c.Overhead())
	return c.SealInPlace(append(append(buf, header...), plain...), len(header))
}

func TestRoundTripInAndOutOfOrder(t *testing.T) {
	hdr := []byte("head")
	for _, cfg := range all {
		tx, rx := session(t, cfg, "salt", "a"), session(t, cfg, "salt", "a")
		var recs [][]byte
		for i := 0; i < 5; i++ {
			recs = append(recs, seal(tx, hdr, bytes.Repeat([]byte{byte(i)}, 1400+i)))
		}
		if tx.Seq() != 5 {
			t.Fatalf("%s: seq=%d", cfg.Type, tx.Seq())
		}
		var nonce Nonce
		for _, i := range []int{3, 0, 4, 1, 2} { // 旁路路径：任意顺序
			got, err := rx.OpenAt(&nonce, uint64(i), make([]byte, 2000), recs[i][4:], hdr)
			if err != nil || !bytes.Equal(got, bytes.Repeat([]byte{byte(i)}, 1400+i)) {
				t.Fatalf("%s: record %d: err=%v", cfg.Type, i, err)
			}
		}
		for i, r := range recs { // 按序路径
			if got, err := rx.Open(make([]byte, 2000), r[4:], hdr); err != nil || len(got) != 1400+i {
				t.Fatalf("%s: in-order record %d: err=%v", cfg.Type, i, err)
			}
		}
	}
}

func TestAuthenticationFailures(t *testing.T) {
	for _, cfg := range all[2:] {
		rec := seal(session(t, cfg, "salt", "a"), []byte("head"), []byte("payload"))
		other := cfg
		other.Password = "different"
		cases := map[string]func() ([]byte, error){
			"wrong password":   func() ([]byte, error) { return session(t, other, "salt", "a").Open(make([]byte, 64), rec[4:], rec[:4]) },
			"other connection": func() ([]byte, error) { return session(t, cfg, "salt2", "a").Open(make([]byte, 64), rec[4:], rec[:4]) },
			"other direction":  func() ([]byte, error) { return session(t, cfg, "salt", "b").Open(make([]byte, 64), rec[4:], rec[:4]) },
			"tampered header": func() ([]byte, error) {
				return session(t, cfg, "salt", "a").Open(make([]byte, 64), rec[4:], []byte("hEad"))
			},
			"tampered body": func() ([]byte, error) {
				b := append([]byte(nil), rec[4:]...)
				b[0] ^= 1
				return session(t, cfg, "salt", "a").Open(make([]byte, 64), b, rec[:4])
			},
		}
		for name, f := range cases {
			if _, err := f(); !errors.Is(err, ErrAuth) {
				t.Errorf("%s: %s: err=%v, want ErrAuth", cfg.Type, name, err)
			}
		}
	}
}

func TestNewSuiteValidation(t *testing.T) {
	if _, err := NewSuite(Config{Type: "rot13"}); err == nil {
		t.Error("unknown cipher accepted")
	}
	for _, cfg := range all[2:] {
		if _, err := NewSuite(Config{Type: cfg.Type}); err == nil {
			t.Errorf("%s: missing password accepted", cfg.Type)
		}
	}
}

func BenchmarkSeal16K(b *testing.B) {
	for _, cfg := range all {
		b.Run(string(cfg.Type), func(b *testing.B) {
			c := session(b, cfg, "salt", "a")
			buf := make([]byte, 16<<10, 17<<10)
			b.SetBytes(int64(len(buf)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				c.SealInPlace(buf, 4)
			}
		})
	}
}
