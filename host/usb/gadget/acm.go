package gadget

import (
	"context"
	"encoding/binary"
	"sync"

	"fev/proto/usbip"
)

const (
	acmSetLineCoding   = 0x20
	acmGetLineCoding   = 0x21
	acmSetControlLines = 0x22
	acmSendBreak       = 0x23
)

type LineCoding struct {
	Baud     uint32
	StopBits uint8
	Parity   uint8
	DataBits uint8
}

type ACM struct {
	mu      sync.Mutex
	buf     []byte
	ready   chan struct{}
	coding  LineCoding
	lines   uint16
	Codings []LineCoding
	Lines   []uint16
}

func NewACM(speed int) *Gadget {
	a := &ACM{ready: make(chan struct{}), coding: LineCoding{Baud: 9600, DataBits: 8}}
	return a.Gadget(speed)
}

func (a *ACM) Gadget(speed int) *Gadget {
	header := []byte{5, 0x24, 0x00, 0x20, 0x01}
	call := []byte{5, 0x24, 0x01, 0x00, 0x01}
	acm := []byte{4, 0x24, 0x02, 0x06}
	union := []byte{5, 0x24, 0x06, 0, 1}
	extra := append(append(append(header, call...), acm...), union...)
	return &Gadget{
		Speed: speed, VID: 0x1209, PID: 0x0001, BCD: 0x0100,
		Class: 2, Manufacturer: "fev", Product: "fev test serial", Serial: "FEVACM0001",
		Interfaces: []Interface{
			{Class: 2, SubClass: 2, Protocol: 1, Extra: extra, Endpoints: []Endpoint{{Addr: 0x83, Attr: 3, MaxPacket: 16, Interval: 9}}},
			{Class: 10, Endpoints: []Endpoint{{Addr: 0x81, Attr: 2, MaxPacket: 512}, {Addr: 0x02, Attr: 2, MaxPacket: 512}}},
		},
		Function: a,
	}
}

func (a *ACM) ClassRequest(_ context.Context, s usbip.Setup, out []byte) ([]byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch s.Request {
	case acmSetLineCoding:
		if len(out) < 7 {
			return nil, usbip.ErrStall
		}
		a.coding = LineCoding{binary.LittleEndian.Uint32(out), out[4], out[5], out[6]}
		a.Codings = append(a.Codings, a.coding)
		return nil, nil
	case acmGetLineCoding:
		b := make([]byte, 7)
		binary.LittleEndian.PutUint32(b, a.coding.Baud)
		b[4], b[5], b[6] = a.coding.StopBits, a.coding.Parity, a.coding.DataBits
		return b, nil
	case acmSetControlLines:
		a.lines = s.Value
		a.Lines = append(a.Lines, s.Value)
		return nil, nil
	case acmSendBreak:
		return nil, nil
	}
	return nil, usbip.ErrStall
}

func (a *ACM) State() (LineCoding, uint16) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.coding, a.lines
}

func (a *ACM) Transfer(ctx context.Context, ep uint8, in bool, out []byte, length int) ([]byte, error) {
	switch {
	case ep == 2 && !in:
		a.mu.Lock()
		a.buf = append(a.buf, out...)
		close(a.ready)
		a.ready = make(chan struct{})
		a.mu.Unlock()
		return nil, nil
	case ep == 1 && in:
		for {
			a.mu.Lock()
			if len(a.buf) > 0 {
				n := min(length, len(a.buf))
				b := append([]byte(nil), a.buf[:n]...)
				a.buf = a.buf[n:]
				a.mu.Unlock()
				return b, nil
			}
			ready := a.ready
			a.mu.Unlock()
			select {
			case <-ready:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	case ep == 3 && in:
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, usbip.ErrStall
}
