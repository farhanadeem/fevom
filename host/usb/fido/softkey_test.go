package fido

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"fev/proto/hidfwd"
)

type guest struct {
	t   *testing.T
	c   net.Conn
	cid uint32
}

func (g *guest) send(cid uint32, cmd byte, data []byte) {
	p := make([]byte, reportLen)
	binary.BigEndian.PutUint32(p, cid)
	p[4] = cmd | 0x80
	binary.BigEndian.PutUint16(p[5:], uint16(len(data)))
	n := copy(p[7:], data)
	hidfwd.WriteFrame(g.c, hidfwd.Report, p)
	for seq := byte(0); n < len(data); seq++ {
		p = make([]byte, reportLen)
		binary.BigEndian.PutUint32(p, cid)
		p[4] = seq
		n += copy(p[5:], data[n:])
		hidfwd.WriteFrame(g.c, hidfwd.Report, p)
	}
}

func (g *guest) recv() (byte, []byte) {
	g.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, p, err := hidfwd.ReadFrame(g.c)
	if err != nil {
		g.t.Fatal(err)
	}
	cmd, n := p[4]&0x7f, int(binary.BigEndian.Uint16(p[5:]))
	msg := append([]byte(nil), p[7:7+min(57, n)]...)
	for len(msg) < n {
		_, p, err = hidfwd.ReadFrame(g.c)
		if err != nil {
			g.t.Fatal(err)
		}
		msg = append(msg, p[5:5+min(59, n-len(msg))]...)
	}
	return cmd, msg
}

func (g *guest) ctap(req []byte) (byte, map[any]any) {
	g.send(g.cid, cmdCBOR, req)
	cmd, msg := g.recv()
	if cmd != cmdCBOR {
		g.t.Fatalf("answered %#x %x", cmd, msg)
	}
	if len(msg) == 1 {
		return msg[0], nil
	}
	v, _, err := decode(msg[1:])
	if err != nil {
		g.t.Fatal(err)
	}
	return msg[0], v.(map[any]any)
}

func relayed(t *testing.T) *guest {
	a, b := net.Pipe()
	key := NewSoftKey()
	go Relay(b, key)
	t.Cleanup(func() { a.Close(); key.Close() })
	g := &guest{t: t, c: a}
	typ, p, err := hidfwd.ReadFrame(a)
	if err != nil || typ != hidfwd.InfoFrame {
		t.Fatalf("first frame %q %v", typ, err)
	}
	if info, err := hidfwd.ParseInfo(p); err != nil || !bytes.Equal(info.Descriptor, hidfwd.FIDODescriptor) {
		t.Fatalf("info %+v %v", info, err)
	}
	nonce := []byte("12345678")
	g.send(broadcast, cmdInit, nonce)
	cmd, msg := g.recv()
	if cmd != cmdInit || !bytes.Equal(msg[:8], nonce) {
		t.Fatalf("init answered %#x %x", cmd, msg)
	}
	g.cid = binary.BigEndian.Uint32(msg[8:])
	return g
}

func TestACredentialMadeThroughTheRelaySignsAnAssertion(t *testing.T) {
	g := relayed(t)
	st, info := g.ctap([]byte{0x04})
	if st != 0 || info[int64(1)].([]any)[0] != "FIDO_2_0" {
		t.Fatalf("getInfo %d %v", st, info)
	}
	cdh := sha256.Sum256([]byte("client data"))
	mc := encode([]byte{0x01}, map[int]any{
		1: cdh[:],
		2: map[string]any{"id": "ssh:"},
		3: map[string]any{"id": []byte{1}, "name": "u"},
		4: []any{map[string]any{"alg": -8, "type": "public-key"}},
	})
	st, cred := g.ctap(mc)
	if st != 0 || cred[int64(1)] != "packed" {
		t.Fatalf("makeCredential %d %v", st, cred)
	}
	ad := cred[int64(2)].([]byte)
	idLen := int(binary.BigEndian.Uint16(ad[37+16:]))
	id := ad[37+18 : 37+18+idLen]
	cose, _, _ := decode(ad[37+18+idLen:])
	pub := ed25519.PublicKey(cose.(map[any]any)[int64(-2)].([]byte))
	ga := encode([]byte{0x02}, map[int]any{1: "ssh:", 2: cdh[:], 3: []any{map[string]any{"id": id, "type": "public-key"}}})
	st, as := g.ctap(ga)
	if st != 0 {
		t.Fatalf("getAssertion %d", st)
	}
	sad, sig := as[int64(2)].([]byte), as[int64(3)].([]byte)
	if !ed25519.Verify(pub, append(append([]byte(nil), sad...), cdh[:]...), sig) {
		t.Fatal("the assertion's signature does not verify")
	}
	st, _ = g.ctap(encode([]byte{0x02}, map[int]any{1: "other", 2: cdh[:], 3: []any{map[string]any{"id": id, "type": "public-key"}}}))
	if st != ctapNoCredentials {
		t.Fatalf("another relying party's assertion: %#x", st)
	}
}

func TestTheGuestIsToldWhenTheKeyGoes(t *testing.T) {
	a, b := net.Pipe()
	key := NewSoftKey()
	go Relay(b, key)
	hidfwd.ReadFrame(a)
	key.Close()
	a.SetReadDeadline(time.Now().Add(5 * time.Second))
	if typ, _, err := hidfwd.ReadFrame(a); err != nil || typ != hidfwd.ClosedFrame {
		t.Fatalf("got %q %v", typ, err)
	}
}

func TestCBORIsCanonical(t *testing.T) {
	b := encode(nil, map[any]any{"b": 1, int64(3): true, "a": []byte{1}, int64(-1): "x"})
	want := []byte{0xa4, 0x03, 0xf5, 0x20, 0x61, 'x', 0x61, 'a', 0x41, 1, 0x61, 'b', 0x01}
	if !bytes.Equal(b, want) {
		t.Fatalf("%x, want %x", b, want)
	}
	if _, _, err := decode([]byte{0x9b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}); err == nil {
		t.Fatal("an array claiming 2^64 items decoded")
	}
}
