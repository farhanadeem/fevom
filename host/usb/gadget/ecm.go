package gadget

import (
	"context"
	"encoding/binary"
	"net"
	"sync"

	"fev/proto/usbip"
)

type ECM struct {
	Addr net.IP
	MAC  net.HardwareAddr

	mu       sync.Mutex
	frames   [][]byte
	ready    chan struct{}
	notified int
	Echoes   int
}

const HostMAC = "02FE00000002"

func NewECM(speed int) *Gadget {
	e := &ECM{Addr: net.IPv4(192, 0, 2, 1).To4(), MAC: net.HardwareAddr{0x02, 0xfe, 0, 0, 0, 1}, ready: make(chan struct{})}
	return e.Gadget(speed)
}

func (e *ECM) Gadget(speed int) *Gadget {
	header := []byte{5, 0x24, 0x00, 0x20, 0x01}
	union := []byte{5, 0x24, 0x06, 0, 1}
	ether := []byte{13, 0x24, 0x0f, 4, 0, 0, 0, 0, 0xea, 0x05, 0, 0, 0}
	return &Gadget{
		Speed: speed, VID: 0x1209, PID: 0x0003, BCD: 0x0100,
		Manufacturer: "fev", Product: "fev test ethernet", Serial: "FEVECM0001", Strings: []string{HostMAC},
		Interfaces: []Interface{
			{Class: 2, SubClass: 6, Extra: append(append(header, union...), ether...), Endpoints: []Endpoint{{Addr: 0x83, Attr: 3, MaxPacket: 16, Interval: 9}}},
			{Class: 10, Endpoints: []Endpoint{{Addr: 0x81, Attr: 2, MaxPacket: 512}, {Addr: 0x02, Attr: 2, MaxPacket: 512}}},
		},
		Function: e,
	}
}

func (e *ECM) ClassRequest(_ context.Context, s usbip.Setup, _ []byte) ([]byte, error) {
	if s.Request >= 0x40 && s.Request <= 0x44 {
		return nil, nil
	}
	return nil, usbip.ErrStall
}

func (e *ECM) Transfer(ctx context.Context, ep uint8, in bool, out []byte, length int) ([]byte, error) {
	switch {
	case ep == 2 && !in:
		if reply := e.answer(out); reply != nil {
			e.mu.Lock()
			e.frames = append(e.frames, reply)
			close(e.ready)
			e.ready = make(chan struct{})
			e.mu.Unlock()
		}
		return nil, nil
	case ep == 1 && in:
		for {
			e.mu.Lock()
			if len(e.frames) > 0 {
				f := e.frames[0]
				e.frames = e.frames[1:]
				e.mu.Unlock()
				return f, nil
			}
			ready := e.ready
			e.mu.Unlock()
			select {
			case <-ready:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	case ep == 3 && in:
		e.mu.Lock()
		n := e.notified
		e.notified++
		e.mu.Unlock()
		switch n {
		case 0:
			return []byte{0xa1, 0x00, 1, 0, 0, 0, 0, 0}, nil
		case 1:
			b := []byte{0xa1, 0x2a, 0, 0, 0, 0, 8, 0, 0, 0, 0, 0, 0, 0, 0, 0}
			binary.LittleEndian.PutUint32(b[8:], 1e9)
			binary.LittleEndian.PutUint32(b[12:], 1e9)
			return b, nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, usbip.ErrStall
}

func (e *ECM) answer(f []byte) []byte {
	if len(f) < 14 {
		return nil
	}
	switch binary.BigEndian.Uint16(f[12:]) {
	case 0x0806:
		a := f[14:]
		if len(a) < 28 || binary.BigEndian.Uint16(a[6:]) != 1 || !net.IP(a[24:28]).Equal(e.Addr) {
			return nil
		}
		r := make([]byte, 14+28)
		copy(r[0:6], f[6:12])
		copy(r[6:12], e.MAC)
		binary.BigEndian.PutUint16(r[12:], 0x0806)
		ra := r[14:]
		copy(ra[0:6], a[0:6])
		binary.BigEndian.PutUint16(ra[6:], 2)
		copy(ra[8:14], e.MAC)
		copy(ra[14:18], e.Addr)
		copy(ra[18:24], a[8:14])
		copy(ra[24:28], a[14:18])
		return r
	case 0x0800:
		ip := f[14:]
		if len(ip) < 20 || ip[0]>>4 != 4 {
			return nil
		}
		hl := int(ip[0]&0xf) * 4
		total := int(binary.BigEndian.Uint16(ip[2:]))
		if hl < 20 || total < hl+8 || total > len(ip) || ip[9] != 1 || !net.IP(ip[16:20]).Equal(e.Addr) || ip[hl] != 8 {
			return nil
		}
		r := append([]byte(nil), f[:14+total]...)
		copy(r[0:6], f[6:12])
		copy(r[6:12], e.MAC)
		rip := r[14:]
		copy(rip[12:16], ip[16:20])
		copy(rip[16:20], ip[12:16])
		rip[10], rip[11] = 0, 0
		binary.BigEndian.PutUint16(rip[10:], checksum(rip[:hl]))
		icmp := rip[hl:total]
		icmp[0] = 0
		icmp[2], icmp[3] = 0, 0
		binary.BigEndian.PutUint16(icmp[2:], checksum(icmp))
		e.mu.Lock()
		e.Echoes++
		e.mu.Unlock()
		return r
	}
	return nil
}

func checksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(b[i])<<8 | uint32(b[i+1])
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	return ^uint16(sum)
}
