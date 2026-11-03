package gadget

import (
	"bytes"
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"fev/proto/usbip"
)

type client struct {
	t    *testing.T
	c    net.Conn
	seq  uint32
	mu   sync.Mutex
	dirs map[uint32]bool
	done chan error
}

func dial(t *testing.T, g *Gadget) *client {
	t.Helper()
	a, b := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- usbip.Serve(b, g, nil) }()
	t.Cleanup(func() { a.Close() })
	return &client{t: t, c: a, dirs: map[uint32]bool{}, done: done}
}

func (c *client) send(s *usbip.Submit) uint32 {
	c.mu.Lock()
	c.seq++
	s.Seq = c.seq
	c.dirs[s.Seq] = s.Dir == usbip.DirIn
	c.mu.Unlock()
	if _, err := c.c.Write(usbip.AppendSubmit(nil, s)); err != nil {
		c.t.Fatal(err)
	}
	return s.Seq
}

func (c *client) reply() (uint32, *usbip.Reply) {
	c.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	cmd, r, err := usbip.ReadReply(c.c, func(seq uint32) (bool, int32) {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.dirs[seq], 0
	})
	if err != nil {
		c.t.Fatal(err)
	}
	return cmd, r
}

func (c *client) control(rt, req uint8, val, idx, length uint16, out []byte) *usbip.Reply {
	s := &usbip.Submit{Dir: usbip.DirOut, Length: uint32(len(out)), Data: out}
	if rt&0x80 != 0 {
		s.Dir, s.Length = usbip.DirIn, uint32(length)
	}
	s.Setup = [8]byte{rt, req, byte(val), byte(val >> 8), byte(idx), byte(idx >> 8), byte(length), byte(length >> 8)}
	seq := c.send(s)
	_, r := c.reply()
	if r.Seq != seq {
		c.t.Fatalf("reply %d for submit %d", r.Seq, seq)
	}
	return r
}

func (c *client) bulk(ep uint32, in bool, out []byte, length int) *usbip.Reply {
	s := &usbip.Submit{EP: ep, Dir: usbip.DirOut, Length: uint32(len(out)), Data: out}
	if in {
		s.Dir, s.Length = usbip.DirIn, uint32(length)
	}
	c.send(s)
	_, r := c.reply()
	return r
}

func TestAGadgetEnumeratesAsTheGuestsHubAsksIt(t *testing.T) {
	for _, speed := range []int{usbip.SpeedHigh, usbip.SpeedSuper} {
		c := dial(t, NewACM(speed))
		d := c.control(0x80, 6, 1<<8, 0, 18, nil).Data
		if len(d) != 18 || binary.LittleEndian.Uint16(d[8:]) != 0x1209 {
			t.Fatalf("device descriptor %x", d)
		}
		head := c.control(0x80, 6, 2<<8, 0, 9, nil).Data
		total := binary.LittleEndian.Uint16(head[2:])
		cfg := c.control(0x80, 6, 2<<8, 0, total, nil).Data
		if len(cfg) != int(total) || cfg[4] != 2 {
			t.Fatalf("config descriptor %x", cfg)
		}
		bos := c.control(0x80, 6, 15<<8, 0, 64, nil)
		if speed == usbip.SpeedSuper && (bos.Status != 0 || bos.Data[1] != 15) {
			t.Fatalf("a SuperSpeed device has no BOS: %+v", bos)
		}
		if speed == usbip.SpeedHigh && bos.Status != -usbip.EPIPE {
			t.Fatalf("a high-speed device answered BOS: %+v", bos)
		}
		if r := c.control(0x00, 9, 1, 0, 0, nil); r.Status != 0 {
			t.Fatalf("set configuration: %d", r.Status)
		}
		if r := c.control(0x80, 6, 3<<8|2, 0x409, 255, nil); string(r.Data[2:]) != string([]byte("f\x00e\x00v\x00 \x00t\x00e\x00s\x00t\x00 \x00s\x00e\x00r\x00i\x00a\x00l\x00")) {
			t.Fatalf("product string %q", r.Data)
		}
	}
}

func TestTheSerialPortEchoesAndKeepsItsLineCoding(t *testing.T) {
	g := NewACM(usbip.SpeedHigh)
	a := g.Function.(*ACM)
	c := dial(t, g)
	coding := []byte{0, 0x10, 0x0e, 0, 0, 0, 8}
	if r := c.control(0x21, acmSetLineCoding, 0, 0, 7, coding); r.Status != 0 {
		t.Fatal(r.Status)
	}
	c.control(0x21, acmSetControlLines, 3, 0, 0, nil)
	if r := c.control(0xa1, acmGetLineCoding, 0, 0, 7, nil); !bytes.Equal(r.Data, coding) {
		t.Fatalf("line coding read back %x", r.Data)
	}
	if lc, lines := a.State(); lc.Baud != 921600 || lines != 3 {
		t.Fatalf("state %+v %#x", lc, lines)
	}
	c.bulk(2, false, []byte("hello"), 0)
	if r := c.bulk(1, true, nil, 3); string(r.Data) != "hel" {
		t.Fatalf("read %q", r.Data)
	}
	if r := c.bulk(1, true, nil, 512); string(r.Data) != "lo" {
		t.Fatalf("read %q", r.Data)
	}
}

func TestAReadWaitingForDataIsUnlinkedWithoutAReply(t *testing.T) {
	c := dial(t, NewACM(usbip.SpeedHigh))
	seq := c.send(&usbip.Submit{EP: 1, Dir: usbip.DirIn, Length: 512})
	c.mu.Lock()
	c.seq++
	u := c.seq
	c.mu.Unlock()
	c.c.Write(usbip.AppendUnlink(nil, &usbip.Unlink{Seq: u, Victim: seq}))
	cmd, r := c.reply()
	if cmd != usbip.RetUnlink || r.Seq != u || r.Status != -usbip.ECONNRESET {
		t.Fatalf("unlink answered %#x %+v", cmd, r)
	}
	if r := c.control(0x80, 0, 0, 0, 2, nil); r.Status != 0 || len(r.Data) != 2 {
		t.Fatalf("after the unlink: %+v", r)
	}
}

func TestTheServerEndsWhenTheGuestGoes(t *testing.T) {
	c := dial(t, NewACM(usbip.SpeedHigh))
	c.send(&usbip.Submit{EP: 1, Dir: usbip.DirIn, Length: 512})
	c.c.Close()
	select {
	case err := <-c.done:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server kept a pending read after the guest went")
	}
}

func cbw(tag, length uint32, in bool, cdb ...byte) []byte {
	b := make([]byte, 31)
	binary.LittleEndian.PutUint32(b, 0x43425355)
	binary.LittleEndian.PutUint32(b[4:], tag)
	binary.LittleEndian.PutUint32(b[8:], length)
	if in {
		b[12] = 0x80
	}
	b[14] = byte(len(cdb))
	copy(b[15:], cdb)
	return b
}

func TestTheDriveReadsBackWhatWasWritten(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "disk"))
	if err != nil {
		t.Fatal(err)
	}
	f.Truncate(1 << 20)
	g, _, err := NewStorage(f, usbip.SpeedHigh)
	if err != nil {
		t.Fatal(err)
	}
	c := dial(t, g)
	csw := func(tag uint32, status byte) {
		t.Helper()
		r := c.bulk(1, true, nil, 13)
		if len(r.Data) != 13 || binary.LittleEndian.Uint32(r.Data[4:]) != tag || r.Data[12] != status {
			t.Fatalf("CSW %x, want tag %d status %d", r.Data, tag, status)
		}
	}
	c.bulk(2, false, cbw(1, 8, true, 0x25, 0, 0, 0, 0, 0, 0, 0, 0, 0), 0)
	if r := c.bulk(1, true, nil, 8); binary.BigEndian.Uint32(r.Data) != 2047 || binary.BigEndian.Uint32(r.Data[4:]) != 512 {
		t.Fatalf("capacity %x", r.Data)
	}
	csw(1, 0)
	data := bytes.Repeat([]byte("fev!"), 256)
	c.bulk(2, false, cbw(2, 1024, false, 0x2a, 0, 0, 0, 0, 7, 0, 0, 2, 0), 0)
	c.bulk(2, false, data[:512], 0)
	c.bulk(2, false, data[512:], 0)
	csw(2, 0)
	c.bulk(2, false, cbw(3, 1024, true, 0x28, 0, 0, 0, 0, 7, 0, 0, 2, 0), 0)
	got := append(c.bulk(1, true, nil, 512).Data, c.bulk(1, true, nil, 512).Data...)
	if !bytes.Equal(got, data) {
		t.Fatal("read back differs")
	}
	csw(3, 0)
	c.bulk(2, false, cbw(4, 512, true, 0x28, 0, 0, 0, 0x08, 0, 0, 0, 1, 0), 0)
	if r := c.bulk(1, true, nil, 512); len(r.Data) != 0 {
		t.Fatalf("a failed read's data phase carried %d bytes", len(r.Data))
	}
	csw(4, 1)
	c.bulk(2, false, cbw(5, 18, true, 0x03, 0, 0, 0, 18, 0), 0)
	if r := c.bulk(1, true, nil, 18); r.Data[2] != 5 || r.Data[12] != 0x21 {
		t.Fatalf("sense %x", r.Data)
	}
	csw(5, 0)
}
