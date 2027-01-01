package wire

import (
	"bytes"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	var b []byte
	payloads := [][]byte{{}, []byte("x"), bytes.Repeat([]byte("a"), MaxPayload)}
	for i, p := range payloads {
		b = AppendFrame(b, KindExpress, uint32(i), ^uint32(i), p)
	}
	full := b
	for i, p := range payloads {
		f, rest, err := NextFrame(b)
		if err != nil || f.Kind != KindExpress || f.Session != uint32(i) || f.Seq != ^uint32(i) || !bytes.Equal(f.Payload, p) {
			t.Fatalf("frame %d: %v", i, err)
		}
		b = rest
	}
	if len(b) != 0 {
		t.Fatalf("%d bytes left", len(b))
	}
	for _, n := range []int{1, FrameHeader - 1, FrameHeader + FrameHeader} {
		if _, _, err := NextFrame(full[FrameHeader : FrameHeader+n]); n < FrameHeader+1 && err == nil {
			t.Fatalf("truncated frame of %d bytes accepted", n)
		}
	}
}

func TestRecordHeader(t *testing.T) {
	b := make([]byte, RecordHeader)
	for _, n := range []int{1, 1500, MaxRecord} {
		PutRecordHeader(b, n)
		if got, err := ParseRecordHeader(b); err != nil || got != n || b[0] != 0 {
			t.Fatalf("n=%d got=%d err=%v first=%d", n, got, err, b[0])
		}
	}
	for _, n := range []int{0, MaxRecord + 1, 0x54435050} {
		PutRecordHeader(b, n)
		if _, err := ParseRecordHeader(b); err == nil {
			t.Fatalf("length %d accepted", n)
		}
	}
}

func TestHandshakeMessages(t *testing.T) {
	h := Hello{Role: RoleDownstream, Caps: CapEarly, Lane: 7, ClientID: [16]byte{1, 2, 3}}
	got, err := ParseHello(h.Marshal())
	if err != nil || *got != h {
		t.Fatalf("got %+v err=%v", got, err)
	}
	a := HelloAck{Lanes: 12, Caps: CapEarly}
	ga, err := ParseHelloAck(a.Marshal())
	if err != nil || *ga != a {
		t.Fatalf("got %+v err=%v", ga, err)
	}
	bad := h.Marshal()
	bad[4] = Version + 1
	if _, err := ParseHello(bad); err == nil {
		t.Fatal("version mismatch accepted")
	}
	if _, err := ParseHello(nil); err == nil {
		t.Fatal("empty hello accepted")
	}
	p := Ping{1, 2, 3, 4, true}
	if gp, ok := ParsePing(p.Marshal()); !ok || gp != p {
		t.Fatalf("ping %+v", gp)
	}
}
