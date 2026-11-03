package serial

import (
	"bytes"
	"encoding/binary"
	"net"
	"os"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"fev/proto/serialfwd"
)

func pty(t *testing.T) (*os.File, string) {
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	fd := m.Fd()
	unix.Syscall(unix.SYS_IOCTL, fd, unix.TIOCPTYGRANT, 0)
	unix.Syscall(unix.SYS_IOCTL, fd, unix.TIOCPTYUNLK, 0)
	name := make([]byte, 128)
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, fd, unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&name[0]))); e != 0 {
		t.Fatal(e)
	}
	return m, string(name[:bytes.IndexByte(name, 0)])
}

func raw921600() serialfwd.Termios2 {
	return serialfwd.Termios2{Cflag: 0x1007 | serialfwd.LCS8 | serialfwd.LCREAD | serialfwd.LCLOCAL, Ispeed: 921600, Ospeed: 921600}
}

func TestTheGuestsTermiosIsTheMacPorts(t *testing.T) {
	m, slave := pty(t)
	g, h := net.Pipe()
	go Relay(h, slave, nil)
	tt := raw921600()
	tt.Cflag |= serialfwd.LPARENB | serialfwd.LCSTOPB
	serialfwd.WriteFrame(g, serialfwd.Termios, append(tt.Marshal(), 0))
	if typ, p, err := serialfwd.ReadFrame(g); err != nil || typ != serialfwd.Termios {
		t.Fatalf("answer %q %x %v", typ, p, err)
	}
	mt, err := unix.IoctlGetTermios(int(m.Fd()), unix.TIOCGETA)
	if err != nil {
		t.Fatal(err)
	}
	if mt.Ospeed != 921600 || mt.Cflag&unix.CSIZE != unix.CS8 || mt.Cflag&unix.PARENB == 0 || mt.Cflag&unix.CSTOPB == 0 || mt.Lflag&unix.ICANON != 0 {
		t.Fatalf("the Mac's termios: speed %d cflag %#x lflag %#x", mt.Ospeed, mt.Cflag, mt.Lflag)
	}
	serialfwd.WriteFrame(g, serialfwd.Data, []byte("to the device"))
	buf := make([]byte, 64)
	n, _ := m.Read(buf)
	if string(buf[:n]) != "to the device" {
		t.Fatalf("the device got %q", buf[:n])
	}
	m.Write([]byte("from the device"))
	if typ, p, _ := serialfwd.ReadFrame(g); typ != serialfwd.Data || string(p) != "from the device" {
		t.Fatalf("the guest got %q %q", typ, p)
	}
	g.Close()
}

func TestAPortThatCannotBeOpenedSaysWhy(t *testing.T) {
	g, h := net.Pipe()
	go Relay(h, "/dev/cu.fev-no-such-port", nil)
	typ, p, err := serialfwd.ReadFrame(g)
	if err != nil || typ != serialfwd.Closed || binary.LittleEndian.Uint32(p) != 2 {
		t.Fatalf("got %q %x %v, want Closed ENOENT", typ, p, err)
	}
}

func TestASpeedTermiosCannotCarryIsSetAnyway(t *testing.T) {
	m, slave := pty(t)
	g, h := net.Pipe()
	go Relay(h, slave, nil)
	tt := raw921600()
	tt.Cflag = tt.Cflag&^serialfwd.LCBAUD | serialfwd.LBOTHER
	tt.Ispeed, tt.Ospeed = 250000, 250000
	serialfwd.WriteFrame(g, serialfwd.Termios, append(tt.Marshal(), 0))
	serialfwd.ReadFrame(g)
	mt, _ := unix.IoctlGetTermios(int(m.Fd()), unix.TIOCGETA)
	if mt.Ospeed != 250000 {
		t.Fatalf("speed %d", mt.Ospeed)
	}
	g.Close()
}

func TestEveryByteComesBackThroughARawLoopbackPort(t *testing.T) {
	m, slave := pty(t)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := m.Read(buf)
			if err != nil {
				return
			}
			m.Write(buf[:n])
		}
	}()
	g, h := net.Pipe()
	go Relay(h, slave, nil)
	tt := raw921600()
	tt.Lflag = serialfwd.LECHOE | serialfwd.LECHOK | serialfwd.LIEXTEN | serialfwd.LECHOCTL | serialfwd.LECHOKE
	tt.Oflag = serialfwd.LONLCR
	copy(tt.CC[:], "\003\034\177\025\004\000\001\000\021\023\032\000\022\017\027\026\000")
	serialfwd.WriteFrame(g, serialfwd.Termios, append(tt.Marshal(), 0))
	if typ, _, err := serialfwd.ReadFrame(g); err != nil || typ != serialfwd.Termios {
		t.Fatalf("the termios' answer: %q %v", typ, err)
	}
	out := make([]byte, 4096)
	for i := range out {
		out[i] = byte(i*7 + i/256)
	}
	g.SetDeadline(time.Now().Add(5 * time.Second))
	go func() {
		for off := 0; off < len(out); off += 1024 {
			serialfwd.WriteFrame(g, serialfwd.Data, out[off:off+1024])
		}
	}()
	var back []byte
	for len(back) < len(out) {
		typ, p, err := serialfwd.ReadFrame(g)
		if err != nil {
			t.Fatalf("after %d bytes: %v", len(back), err)
		}
		if typ == serialfwd.Data {
			back = append(back, p...)
		}
	}
	if !bytes.Equal(back, out) {
		for i := range out {
			if back[i] != out[i] {
				t.Fatalf("byte %d came back %#x, sent %#x", i, back[i], out[i])
			}
		}
	}
	g.Close()
}

func TestTheMacsTtyGetsLinuxsCharacters(t *testing.T) {
	tt := raw921600()
	copy(tt.CC[:], "\003\034\177\025\004\000\001\000\021\023\032\000\022\017\027\026\000")
	tt.Lflag = serialfwd.LIEXTEN
	m, _ := MacTermios(tt)
	for name, i := range map[string]int{"VEOL": unix.VEOL, "VEOL2": unix.VEOL2, "VDISCARD": unix.VDISCARD, "VSTATUS": unix.VSTATUS, "VDSUSP": unix.VDSUSP, "VLNEXT": unix.VLNEXT} {
		if m.Cc[i] != 0xff {
			t.Errorf("%s is %#x, not off", name, m.Cc[i])
		}
	}
	if m.Cc[unix.VINTR] != 3 || m.Cc[unix.VSTART] != 0x11 || m.Cc[unix.VSTOP] != 0x13 || m.Cc[unix.VMIN] != 1 || m.Cc[unix.VTIME] != 0 {
		t.Errorf("characters %v", m.Cc)
	}
	tt.Lflag |= serialfwd.LICANON
	if m, _ := MacTermios(tt); m.Cc[unix.VLNEXT] != 0x16 {
		t.Errorf("canonical input's VLNEXT is %#x", m.Cc[unix.VLNEXT])
	}
}
