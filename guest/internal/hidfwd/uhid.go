package hidfwd

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	wire "fev/proto/hidfwd"
)

const (
	uhidDestroy     = 1
	uhidOpen        = 4
	uhidClose       = 5
	uhidOutput      = 6
	uhidGetRpt      = 9
	uhidGetRptReply = 10
	uhidCreate2     = 11
	uhidInput2      = 12
	uhidSetRpt      = 13
	uhidSetRptReply = 14

	busUSB    = 0x03
	EventSize = 4 + 4372
	eio       = 5
)

const dialBound = 10 * time.Second

type Device struct {
	u    io.ReadWriteCloser
	info wire.Info
	dial func(ctx context.Context) (io.ReadWriteCloser, error)
	logf func(format string, args ...any)

	wmu sync.Mutex

	mu     sync.Mutex
	stream io.ReadWriteCloser
	closed bool
	done   chan struct{}
}

func Open(info wire.Info, phys string, dial func(ctx context.Context) (io.ReadWriteCloser, error), logf func(string, ...any)) (*Device, error) {
	u, err := os.OpenFile("/dev/uhid", os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	d, err := New(u, info, phys, dial, logf)
	if err != nil {
		u.Close()
	}
	return d, err
}

func New(u io.ReadWriteCloser, info wire.Info, phys string, dial func(ctx context.Context) (io.ReadWriteCloser, error), logf func(string, ...any)) (*Device, error) {
	if len(info.Descriptor) == 0 || len(info.Descriptor) > 4096 || len(info.Name) > 127 || len(phys) > 63 || len(info.Serial) > 63 {
		return nil, wire.ErrFrame
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	d := &Device{u: u, info: info, dial: dial, logf: logf, done: make(chan struct{})}
	ev := make([]byte, EventSize)
	le := binary.LittleEndian
	le.PutUint32(ev, uhidCreate2)
	c := ev[4:]
	copy(c[0:127], info.Name)
	copy(c[128:191], phys)
	copy(c[192:255], info.Serial)
	le.PutUint16(c[256:], uint16(len(info.Descriptor)))
	le.PutUint16(c[258:], busUSB)
	le.PutUint32(c[260:], info.Vendor)
	le.PutUint32(c[264:], info.Product)
	le.PutUint32(c[268:], info.Version)
	copy(c[276:], info.Descriptor)
	if _, err := u.Write(ev); err != nil {
		return nil, fmt.Errorf("uhid: create: %w", err)
	}
	go d.loop()
	return d, nil
}

func (d *Device) Done() <-chan struct{} { return d.done }

func (d *Device) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		<-d.done
		return nil
	}
	d.closed = true
	s := d.stream
	d.stream = nil
	d.mu.Unlock()
	if s != nil {
		s.Close()
	}
	ev := make([]byte, 4)
	binary.LittleEndian.PutUint32(ev, uhidDestroy)
	d.write(ev)
	err := d.u.Close()
	<-d.done
	return err
}

func (d *Device) write(p []byte) error {
	d.wmu.Lock()
	defer d.wmu.Unlock()
	_, err := d.u.Write(p)
	return err
}

func (d *Device) loop() {
	defer close(d.done)
	le := binary.LittleEndian
	buf := make([]byte, EventSize)
	for {
		n, err := d.u.Read(buf)
		if err != nil {
			d.mu.Lock()
			closed := d.closed
			d.mu.Unlock()
			if !closed {
				d.logf("hidfwd: %s: uhid: %v", d.info.Name, err)
			}
			d.drop(nil)
			return
		}
		if n < 4 {
			continue
		}
		switch le.Uint32(buf) {
		case uhidOpen:
			d.connect()
		case uhidClose:
			d.drop(nil)
		case uhidOutput:
			if n < 4+4096+2 {
				continue
			}
			size := min(int(le.Uint16(buf[4+4096:])), 4096)
			data := buf[4 : 4+size]
			if len(data) == 65 && data[0] == 0 {
				data = data[1:]
			}
			s := d.current()
			if s == nil {
				s = d.connect()
			}
			if s != nil {
				if err := wire.WriteFrame(s, wire.Report, data); err != nil {
					d.drop(s)
				}
			}
		case uhidGetRpt, uhidSetRpt:
			reply := make([]byte, 4+4+2+2)
			t := uint32(uhidGetRptReply)
			if le.Uint32(buf) == uhidSetRpt {
				t = uhidSetRptReply
			}
			le.PutUint32(reply, t)
			copy(reply[4:8], buf[4:8])
			le.PutUint16(reply[8:], eio)
			d.write(reply)
		}
	}
}

func (d *Device) current() io.ReadWriteCloser {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stream
}

func (d *Device) connect() io.ReadWriteCloser {
	d.mu.Lock()
	if d.stream != nil || d.closed {
		s := d.stream
		d.mu.Unlock()
		return s
	}
	d.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), dialBound)
	s, err := d.dial(ctx)
	cancel()
	if err != nil {
		d.logf("hidfwd: %s: the Mac's key: %v", d.info.Name, err)
		return nil
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		s.Close()
		return nil
	}
	d.stream = s
	d.mu.Unlock()
	go d.pump(s)
	return s
}

func (d *Device) drop(s io.ReadWriteCloser) {
	d.mu.Lock()
	if s == nil {
		s = d.stream
	}
	if s != nil && d.stream == s {
		d.stream = nil
	}
	d.mu.Unlock()
	if s != nil {
		s.Close()
	}
}

func (d *Device) pump(s io.ReadWriteCloser) {
	defer d.drop(s)
	typ, p, err := wire.ReadFrame(s)
	if err != nil || typ != wire.InfoFrame {
		return
	}
	if info, err := wire.ParseInfo(p); err != nil || string(info.Descriptor) != string(d.info.Descriptor) {
		d.logf("hidfwd: %s: the Mac's key is another device now", d.info.Name)
		return
	}
	le := binary.LittleEndian
	in := make([]byte, 6+wire.MaxFrame)
	for {
		typ, p, err := wire.ReadFrame(s)
		if err != nil {
			if !errors.Is(err, io.EOF) && d.current() == s {
				d.logf("hidfwd: %s: %v", d.info.Name, err)
			}
			return
		}
		switch typ {
		case wire.ClosedFrame:
			return
		case wire.Report:
			le.PutUint32(in, uhidInput2)
			le.PutUint16(in[4:], uint16(len(p)))
			copy(in[6:], p)
			if d.write(in[:6+len(p)]) != nil {
				return
			}
		}
	}
}
