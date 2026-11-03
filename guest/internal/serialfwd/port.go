//go:build linux

package serialfwd

import (
	"context"
	"encoding/binary"
	"net"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"fev/guest/internal/cuse"
	wire "fev/proto/serialfwd"
)

const maxBuffered = 256 << 10

type Port struct {
	Dial func(ctx context.Context) (net.Conn, error)

	mu       sync.Mutex
	termios  wire.Termios2
	opens    int
	conn     net.Conn
	buf      []byte
	gone     error
	changed  chan struct{}
	wake     func()
	reqMu    sync.Mutex
	answers  chan frame
	room     chan struct{}
	Overruns uint64
}

func (p *Port) flowControl() bool {
	return p.termios.Cflag&wire.LCRTSCTS != 0 || p.termios.Iflag&wire.LIXOFF != 0
}

type frame struct {
	typ byte
	p   []byte
}

func defaultTermios() wire.Termios2 {
	t := wire.Termios2{
		Iflag:  wire.LICRNL | wire.LIXON,
		Oflag:  wire.LOPOST | wire.LONLCR,
		Cflag:  13 | wire.LCS8 | wire.LCREAD | wire.LHUPCL | wire.LCLOCAL,
		Lflag:  wire.LISIG | wire.LICANON | wire.LECHO | wire.LECHOE | wire.LECHOK | wire.LECHOCTL | wire.LECHOKE | wire.LIEXTEN,
		Ispeed: 9600, Ospeed: 9600,
	}
	copy(t.CC[:], "\003\034\177\025\004\000\001\000\021\023\032\000\022\017\027\026\000")
	return t
}

func NewPort(dial func(ctx context.Context) (net.Conn, error)) *Port {
	return &Port{Dial: dial, termios: defaultTermios(), changed: make(chan struct{})}
}

func (p *Port) signal() {
	close(p.changed)
	p.changed = make(chan struct{})
	if w := p.wake; w != nil {
		p.wake = nil
		go w()
	}
}

func (p *Port) Open(flags uint32) (cuse.Handle, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.opens == 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := p.Dial(ctx)
		if err != nil {
			return nil, unix.EIO
		}
		p.conn, p.buf, p.gone = c, nil, nil
		p.answers = make(chan frame, 1)
		p.room = make(chan struct{}, 1)
		go p.read(c, p.answers)
		p.mu.Unlock()
		_, err = p.request(context.Background(), wire.Termios, append(p.termios.Marshal(), 0))
		p.mu.Lock()
		if err != nil {
			c.Close()
			p.conn = nil
			return nil, err
		}
	}
	p.opens++
	return &handle{p: p}, nil
}

func (p *Port) read(c net.Conn, answers chan frame) {
	for {
		typ, b, err := wire.ReadFrame(c)
		p.mu.Lock()
		switch {
		case err != nil:
			if p.gone == nil {
				p.gone = unix.EIO
			}
		case typ == wire.Data:
			if len(p.buf)+len(b) > maxBuffered && !p.flowControl() {
				p.Overruns += uint64(len(b))
				break
			}
			p.buf = append(p.buf, b...)
		case typ == wire.Closed:
			p.gone = unix.EIO
		default:
			p.mu.Unlock()
			answers <- frame{typ, b}
			continue
		}
		full := len(p.buf) >= maxBuffered && p.flowControl()
		p.signal()
		gone := p.gone != nil
		p.mu.Unlock()
		if gone {
			close(answers)
			return
		}
		for full {
			<-p.room
			p.mu.Lock()
			full = len(p.buf) >= maxBuffered && p.flowControl() && p.gone == nil
			p.mu.Unlock()
		}
	}
}

func (p *Port) request(ctx context.Context, typ byte, payload []byte) ([]byte, error) {
	p.reqMu.Lock()
	defer p.reqMu.Unlock()
	p.mu.Lock()
	c, answers := p.conn, p.answers
	p.mu.Unlock()
	if c == nil {
		return nil, unix.EIO
	}
	if err := wire.WriteFrame(c, typ, payload); err != nil {
		return nil, unix.EIO
	}
	select {
	case f, ok := <-answers:
		if !ok {
			return nil, unix.EIO
		}
		if f.typ == wire.Error && len(f.p) >= 4 {
			return nil, unix.Errno(binary.LittleEndian.Uint32(f.p))
		}
		return f.p, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type handle struct{ p *Port }

func (h *handle) Release() {
	p := h.p
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opens--
	if p.opens == 0 && p.conn != nil {
		p.conn.Close()
		p.conn = nil
		p.buf = nil
		select {
		case p.room <- struct{}{}:
		default:
		}
	}
}

func (h *handle) Read(ctx context.Context, size int, nonblock bool) ([]byte, error) {
	p := h.p
	p.mu.Lock()
	defer p.mu.Unlock()
	vmin, vtime := int(p.termios.CC[wire.LVMIN]), time.Duration(p.termios.CC[wire.LVTIME])*100*time.Millisecond
	if p.termios.Lflag&wire.LICANON != 0 {
		vmin, vtime = 1, 0
	}
	want := min(max(vmin, 1), size)
	var timer <-chan time.Time
	if vtime > 0 && vmin == 0 {
		timer = time.After(vtime)
	}
	for len(p.buf) < want {
		if p.gone != nil {
			break
		}
		if nonblock && len(p.buf) == 0 {
			return nil, unix.EAGAIN
		}
		if vmin == 0 && vtime == 0 {
			break
		}
		if vtime > 0 && vmin > 0 && len(p.buf) > 0 {
			timer = time.After(vtime)
		}
		ch := p.changed
		p.mu.Unlock()
		select {
		case <-ch:
		case <-timer:
			p.mu.Lock()
			goto out
		case <-ctx.Done():
			p.mu.Lock()
			return nil, ctx.Err()
		}
		p.mu.Lock()
	}
out:
	n := min(size, len(p.buf))
	b := append([]byte(nil), p.buf[:n]...)
	p.buf = p.buf[n:]
	select {
	case p.room <- struct{}{}:
	default:
	}
	return b, nil
}

func (h *handle) Write(ctx context.Context, b []byte, nonblock bool) (int, error) {
	p := h.p
	p.mu.Lock()
	c, gone := p.conn, p.gone
	p.mu.Unlock()
	if c == nil || gone != nil {
		return 0, unix.EIO
	}
	for off := 0; off < len(b); off += wire.MaxFrame {
		if err := wire.WriteFrame(c, wire.Data, b[off:min(off+wire.MaxFrame, len(b))]); err != nil {
			return off, unix.EIO
		}
	}
	return len(b), nil
}

func (h *handle) Poll(wake func()) uint32 {
	p := h.p
	p.mu.Lock()
	defer p.mu.Unlock()
	ev := uint32(unix.POLLOUT | pollWrNorm)
	if len(p.buf) > 0 {
		ev |= unix.POLLIN | pollRdNorm
	}
	if p.gone != nil {
		ev |= unix.POLLHUP | unix.POLLIN
	}
	if ev&unix.POLLIN == 0 && wake != nil {
		p.wake = wake
	}
	return ev
}

const (
	pollRdNorm = 0x40
	pollWrNorm = 0x100
)

const termiosLen = 36

func (h *handle) IoctlSizes(cmd uint32) (int, int, bool) {
	switch cmd {
	case unix.TCGETS:
		return 0, termiosLen, true
	case unix.TCSETS, unix.TCSETSW, unix.TCSETSF:
		return termiosLen, 0, true
	case unix.TCGETS2:
		return 0, wire.TermiosLen, true
	case unix.TCSETS2, unix.TCSETSW2, unix.TCSETSF2:
		return wire.TermiosLen, 0, true
	case unix.TIOCMGET, unix.TIOCINQ, unix.TIOCOUTQ:
		return 0, 4, true
	case unix.TIOCMSET, unix.TIOCMBIS, unix.TIOCMBIC:
		return 4, 0, true
	case unix.TIOCGWINSZ:
		return 0, 8, true
	case unix.TIOCSWINSZ:
		return 8, 0, true
	case unix.TIOCGLCKTRMIOS:
		return 0, termiosLen, true
	case unix.TCFLSH, unix.TCSBRK, unix.TCSBRKP, unix.TIOCSBRK, unix.TIOCCBRK, unix.TCXONC, unix.TIOCEXCL, unix.TIOCNXCL:
		return 0, 0, true
	}
	return 0, 0, false
}

func (h *handle) Ioctl(ctx context.Context, cmd uint32, arg uint64, in []byte) (int32, []byte, error) {
	p := h.p
	le := binary.LittleEndian
	switch cmd {
	case unix.TCGETS, unix.TCGETS2, unix.TIOCGLCKTRMIOS:
		p.mu.Lock()
		b := p.termios.Marshal()
		p.mu.Unlock()
		if cmd == unix.TIOCGLCKTRMIOS {
			return 0, make([]byte, termiosLen), nil
		}
		if cmd == unix.TCGETS {
			b = b[:termiosLen]
		}
		return 0, b, nil
	case unix.TCSETS, unix.TCSETSW, unix.TCSETSF, unix.TCSETS2, unix.TCSETSW2, unix.TCSETSF2:
		p.mu.Lock()
		t := p.termios
		p.mu.Unlock()
		full := append(append([]byte(nil), in...), make([]byte, wire.TermiosLen-len(in))...)
		n, _ := wire.ParseTermios2(full)
		if len(in) == termiosLen {
			s := wire.Bauds[n.Cflag&wire.LCBAUD]
			if n.Cflag&wire.LCBAUD == wire.LBOTHER {
				s = t.Ospeed
			}
			n.Ispeed, n.Ospeed = s, s
		}
		action := byte(0)
		switch cmd {
		case unix.TCSETSW, unix.TCSETSW2:
			action = 1
		case unix.TCSETSF, unix.TCSETSF2:
			action = 2
		}
		if _, err := p.request(ctx, wire.Termios, append(n.Marshal(), action)); err != nil {
			return 0, nil, err
		}
		p.mu.Lock()
		p.termios = n
		if action == 2 {
			p.buf = nil
		}
		p.mu.Unlock()
		return 0, nil, nil
	case unix.TIOCMGET, unix.TIOCMSET, unix.TIOCMBIS, unix.TIOCMBIC:
		op, bits := byte(3), uint32(0)
		switch cmd {
		case unix.TIOCMSET:
			op = 0
		case unix.TIOCMBIS:
			op = 1
		case unix.TIOCMBIC:
			op = 2
		}
		if len(in) >= 4 {
			bits = le.Uint32(in)
		}
		b, err := p.request(ctx, wire.Modem, le.AppendUint32([]byte{op}, bits))
		if err != nil {
			return 0, nil, err
		}
		if op == 3 {
			return 0, b, nil
		}
		return 0, nil, nil
	case unix.TIOCINQ, unix.TIOCOUTQ:
		b, err := p.request(ctx, wire.Queue, nil)
		if err != nil || len(b) < 8 {
			return 0, nil, unix.EIO
		}
		if cmd == unix.TIOCOUTQ {
			return 0, b[4:8], nil
		}
		p.mu.Lock()
		n := uint32(len(p.buf)) + le.Uint32(b)
		p.mu.Unlock()
		return 0, le.AppendUint32(nil, n), nil
	case unix.TCFLSH:
		if arg > 2 {
			return 0, nil, unix.EINVAL
		}
		if arg != 1 {
			p.mu.Lock()
			p.buf = nil
			p.mu.Unlock()
		}
		_, err := p.request(ctx, wire.Flush, []byte{byte(arg)})
		return 0, nil, err
	case unix.TCSBRK, unix.TCSBRKP:
		if _, err := p.request(ctx, wire.Drain, nil); err != nil {
			return 0, nil, err
		}
		if cmd == unix.TCSBRK && arg != 0 {
			return 0, nil, nil
		}
		_, err := p.request(ctx, wire.Break, []byte{2})
		return 0, nil, err
	case unix.TIOCSBRK, unix.TIOCCBRK:
		on := byte(0)
		if cmd == unix.TIOCSBRK {
			on = 1
		}
		_, err := p.request(ctx, wire.Break, []byte{on})
		return 0, nil, err
	case unix.TIOCGWINSZ:
		return 0, make([]byte, 8), nil
	case unix.TIOCSWINSZ, unix.TCXONC, unix.TIOCEXCL, unix.TIOCNXCL:
		return 0, nil, nil
	}
	return 0, nil, unix.ENOTTY
}
