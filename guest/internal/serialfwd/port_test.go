//go:build linux

package serialfwd

import (
	"context"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	wire "fev/proto/serialfwd"
)

type mac struct {
	c       net.Conn
	termios chan wire.Termios2
}

func newPort(t *testing.T) (*Port, *mac) {
	t.Helper()
	m := &mac{termios: make(chan wire.Termios2, 16)}
	p := NewPort(func(context.Context) (net.Conn, error) {
		a, b := net.Pipe()
		m.c = b
		go m.serve()
		return a, nil
	})
	return p, m
}

func (m *mac) serve() {
	for {
		typ, p, err := wire.ReadFrame(m.c)
		if err != nil {
			return
		}
		switch typ {
		case wire.Data:
		case wire.Termios:
			t, _ := wire.ParseTermios2(p)
			m.termios <- t
			wire.WriteFrame(m.c, typ, nil)
		case wire.Modem:
			wire.WriteFrame(m.c, typ, []byte{6, 0, 0, 0})
		case wire.Queue:
			wire.WriteFrame(m.c, typ, make([]byte, 8))
		default:
			wire.WriteFrame(m.c, typ, nil)
		}
	}
}

func TestTheFirstOpenSetsTheTermiosTheGuestLastLeft(t *testing.T) {
	p, m := newPort(t)
	h, err := p.Open(0)
	if err != nil {
		t.Fatal(err)
	}
	if got := <-m.termios; got.Speed() != 9600 || got.Lflag&wire.LICANON == 0 {
		t.Fatalf("the defaults: %+v", got)
	}
	raw := p.termios
	raw.Lflag = 0
	raw.Cflag = raw.Cflag&^wire.LCBAUD | 0x1007
	if _, _, err := h.Ioctl(context.Background(), unix.TCSETS, 0, raw.Marshal()[:36]); err != nil {
		t.Fatal(err)
	}
	if got := <-m.termios; got.Speed() != 921600 || got.Ospeed != 921600 {
		t.Fatalf("TCSETS at B921600 reached the Mac as %+v", got)
	}
	h.Release()
	h, _ = p.Open(0)
	if got := <-m.termios; got.Speed() != 921600 {
		t.Fatalf("the second open set %+v", got)
	}
	h.Release()
}

func TestAReadKeepsVMINAndVTIME(t *testing.T) {
	p, m := newPort(t)
	h, _ := p.Open(0)
	<-m.termios
	p.mu.Lock()
	p.termios.Lflag = 0
	p.termios.CC[wire.LVMIN], p.termios.CC[wire.LVTIME] = 0, 2
	p.mu.Unlock()
	start := time.Now()
	b, err := h.Read(context.Background(), 100, false)
	if err != nil || len(b) != 0 || time.Since(start) < 150*time.Millisecond {
		t.Fatalf("VMIN 0 VTIME 2: %q %v after %v", b, err, time.Since(start))
	}
	go wire.WriteFrame(m.c, wire.Data, []byte("abc"))
	b, err = h.Read(context.Background(), 100, false)
	if err != nil || string(b) != "abc" {
		t.Fatalf("read %q %v", b, err)
	}
	if _, err := h.Read(context.Background(), 100, true); err != unix.EAGAIN {
		t.Fatalf("a non-blocking read of nothing: %v", err)
	}
	h.Release()
}

func TestInputNobodyReadsIsDroppedWithoutFlowControl(t *testing.T) {
	p, m := newPort(t)
	h, _ := p.Open(0)
	<-m.termios
	chunk := make([]byte, 64<<10)
	for i := 0; i < 8; i++ {
		if err := wire.WriteFrame(m.c, wire.Data, chunk); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := h.Ioctl(context.Background(), unix.TIOCMGET, 0, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream stopped being read")
	}
	p.mu.Lock()
	held, dropped := len(p.buf), p.Overruns
	p.mu.Unlock()
	if held > maxBuffered || dropped == 0 {
		t.Fatalf("held %d, dropped %d", held, dropped)
	}
	h.Release()
}

func TestThePortGoneEndsAWaitingRead(t *testing.T) {
	p, m := newPort(t)
	h, _ := p.Open(0)
	<-m.termios
	p.mu.Lock()
	p.termios.Lflag = 0
	p.mu.Unlock()
	go func() {
		time.Sleep(50 * time.Millisecond)
		wire.WriteFrame(m.c, wire.Closed, []byte{6, 0, 0, 0})
		m.c.Close()
	}()
	b, err := h.Read(context.Background(), 10, false)
	if err != nil || len(b) != 0 {
		t.Fatalf("read %q %v, want end of file", b, err)
	}
	if _, err := h.Write(context.Background(), []byte("x"), false); err != unix.EIO {
		t.Fatalf("a write after: %v", err)
	}
	h.Release()
}
