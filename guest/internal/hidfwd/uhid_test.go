package hidfwd

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	wire "fev/proto/hidfwd"
)

type fakeUhid struct {
	events chan []byte
	writes chan []byte
	closed chan struct{}
}

func newFakeUhid() *fakeUhid {
	return &fakeUhid{events: make(chan []byte, 8), writes: make(chan []byte, 64), closed: make(chan struct{})}
}

func (f *fakeUhid) Read(p []byte) (int, error) {
	select {
	case ev := <-f.events:
		return copy(p, ev), nil
	case <-f.closed:
		return 0, errors.New("closed")
	}
}

func (f *fakeUhid) Write(p []byte) (int, error) {
	f.writes <- append([]byte(nil), p...)
	return len(p), nil
}

func (f *fakeUhid) Close() error { close(f.closed); return nil }

func (f *fakeUhid) event(typ uint32, payload []byte) {
	ev := make([]byte, EventSize)
	binary.LittleEndian.PutUint32(ev, typ)
	copy(ev[4:], payload)
	f.events <- ev
}

func (f *fakeUhid) next(t *testing.T, typ uint32) []byte {
	t.Helper()
	select {
	case w := <-f.writes:
		if got := binary.LittleEndian.Uint32(w); got != typ {
			t.Fatalf("uhid write of type %d, not %d", got, typ)
		}
		return w[4:]
	case <-time.After(5 * time.Second):
		t.Fatalf("no uhid write of type %d", typ)
		return nil
	}
}

func output(report []byte) []byte {
	p := make([]byte, 4096+3)
	copy(p, report)
	binary.LittleEndian.PutUint16(p[4096:], uint16(len(report)))
	return p
}

var testInfo = wire.Info{Name: "Test Key", Vendor: 0x1050, Product: 0x0407, Version: 0x0526, Serial: "S1", Descriptor: wire.FIDODescriptor}

func TestAKeyIsAStreamOnlyWhileItsNodeIsOpen(t *testing.T) {
	u := newFakeUhid()
	streams := make(chan net.Conn, 2)
	dial := func(context.Context) (io.ReadWriteCloser, error) {
		ours, theirs := net.Pipe()
		streams <- theirs
		return ours, nil
	}
	d, err := New(u, testInfo, "fev-key:1-2", dial, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	c := u.next(t, uhidCreate2)
	le := binary.LittleEndian
	if string(bytes.TrimRight(c[0:128], "\x00")) != "Test Key" || string(bytes.TrimRight(c[128:192], "\x00")) != "fev-key:1-2" ||
		le.Uint32(c[260:]) != 0x1050 || le.Uint32(c[264:]) != 0x0407 || int(le.Uint16(c[256:])) != len(wire.FIDODescriptor) ||
		!bytes.Equal(c[276:276+len(wire.FIDODescriptor)], wire.FIDODescriptor) {
		t.Fatalf("create2: % x", c[:300])
	}
	select {
	case <-streams:
		t.Fatal("a stream before any open")
	case <-time.After(50 * time.Millisecond):
	}
	for round := 0; round < 2; round++ {
		u.event(uhidOpen, nil)
		var mac net.Conn
		select {
		case mac = <-streams:
		case <-time.After(5 * time.Second):
			t.Fatal("no stream at the open")
		}
		if err := wire.WriteInfo(mac, testInfo); err != nil {
			t.Fatal(err)
		}
		report := bytes.Repeat([]byte{byte(round + 1)}, 64)
		u.event(uhidOutput, output(append([]byte{0}, report...)))
		typ, p, err := wire.ReadFrame(mac)
		if err != nil || typ != wire.Report || !bytes.Equal(p, report) {
			t.Fatalf("round %d: the Mac read %q % x %v", round, typ, p, err)
		}
		answer := bytes.Repeat([]byte{0xa0 + byte(round)}, 64)
		go wire.WriteFrame(mac, wire.Report, answer)
		in := u.next(t, uhidInput2)
		if int(le.Uint16(in)) != 64 || !bytes.Equal(in[2:66], answer) {
			t.Fatalf("input2: % x", in)
		}
		u.event(uhidGetRpt, []byte{7, 0, 0, 0})
		r := u.next(t, uhidGetRptReply)
		if le.Uint32(r) != 7 || le.Uint16(r[4:]) != eio {
			t.Errorf("get report reply: % x", r)
		}
		u.event(uhidClose, nil)
		mac.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := mac.Read(make([]byte, 1)); err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("round %d: the stream outlived the close: %v", round, err)
		}
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	u.next(t, uhidDestroy)
	select {
	case <-d.Done():
	default:
		t.Error("not done after Close")
	}
}

func TestAStreamToAnotherKeyIsRefused(t *testing.T) {
	u := newFakeUhid()
	streams := make(chan net.Conn, 2)
	dial := func(context.Context) (io.ReadWriteCloser, error) {
		ours, theirs := net.Pipe()
		streams <- theirs
		return ours, nil
	}
	d, err := New(u, testInfo, "fev-key:1-2", dial, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	u.next(t, uhidCreate2)
	u.event(uhidOpen, nil)
	mac := <-streams
	other := testInfo
	other.Descriptor = []byte{0x06, 0x00, 0xff}
	if err := wire.WriteInfo(mac, other); err != nil {
		t.Fatal(err)
	}
	mac.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := mac.Read(make([]byte, 1)); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the stream to another key stayed open: %v", err)
	}
}

func TestAKeyUhidCannotTakeIsRefused(t *testing.T) {
	for name, info := range map[string]wire.Info{
		"no descriptor": {Name: "k"},
		"a long name":   {Name: string(bytes.Repeat([]byte("n"), 128)), Descriptor: []byte{1}},
	} {
		if _, err := New(newFakeUhid(), info, "fev-key:1", nil, nil); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
}
