package gadget

import (
	"context"
	"encoding/binary"
	"unicode/utf16"

	"fev/proto/usbip"
)

const (
	reqGetStatus     = 0x00
	reqClearFeature  = 0x01
	reqSetFeature    = 0x03
	reqGetDescriptor = 0x06
	reqGetConfig     = 0x08
	reqSetConfig     = 0x09
	reqGetInterface  = 0x0a
	reqSetInterface  = 0x0b
	reqSetSel        = 0x30
	reqSetIsochDelay = 0x31

	dtDevice      = 1
	dtConfig      = 2
	dtString      = 3
	dtInterface   = 4
	dtEndpoint    = 5
	dtQualifier   = 6
	dtBOS         = 15
	dtSSCompanion = 48
)

type Endpoint struct {
	Addr      uint8
	Attr      uint8
	MaxPacket uint16
	Interval  uint8
}

type Interface struct {
	Class, SubClass, Protocol uint8
	Extra                     []byte
	Endpoints                 []Endpoint
}

type Function interface {
	ClassRequest(ctx context.Context, s usbip.Setup, out []byte) ([]byte, error)
	Transfer(ctx context.Context, ep uint8, in bool, out []byte, length int) ([]byte, error)
}

type Gadget struct {
	Speed                  int
	VID, PID, BCD          uint16
	Class, SubClass, Proto uint8
	Manufacturer, Product  string
	Serial                 string
	Strings                []string
	Interfaces             []Interface
	Function               Function

	config uint8
}

func (g *Gadget) super() bool { return g.Speed >= usbip.SpeedSuper }

func (g *Gadget) deviceDescriptor() []byte {
	bcdUSB, mps0 := uint16(0x0200), uint8(64)
	if g.super() {
		bcdUSB, mps0 = 0x0320, 9
	}
	d := []byte{18, dtDevice, 0, 0, g.Class, g.SubClass, g.Proto, mps0, 0, 0, 0, 0, 0, 0, 1, 2, 3, 1}
	binary.LittleEndian.PutUint16(d[2:], bcdUSB)
	binary.LittleEndian.PutUint16(d[8:], g.VID)
	binary.LittleEndian.PutUint16(d[10:], g.PID)
	binary.LittleEndian.PutUint16(d[12:], g.BCD)
	return d
}

func (g *Gadget) configDescriptor() []byte {
	d := []byte{9, dtConfig, 0, 0, uint8(len(g.Interfaces)), 1, 0, 0x80, 50}
	for i, it := range g.Interfaces {
		d = append(d, 9, dtInterface, uint8(i), 0, uint8(len(it.Endpoints)), it.Class, it.SubClass, it.Protocol, 0)
		d = append(d, it.Extra...)
		for _, e := range it.Endpoints {
			mp := e.MaxPacket
			if g.super() && e.Attr == 2 {
				mp = 1024
			}
			d = append(d, 7, dtEndpoint, e.Addr, e.Attr, uint8(mp), uint8(mp>>8), e.Interval)
			if g.super() {
				burst := uint8(0)
				if e.Attr == 2 {
					burst = 15
				}
				d = append(d, 6, dtSSCompanion, burst, 0, 0, 0)
				if e.Attr == 3 {
					binary.LittleEndian.PutUint16(d[len(d)-2:], mp)
				}
			}
		}
	}
	binary.LittleEndian.PutUint16(d[2:], uint16(len(d)))
	return d
}

func (g *Gadget) bos() []byte {
	d := []byte{5, dtBOS, 0, 0, 2,
		7, 16, 2, 0x02, 0, 0, 0,
		10, 16, 3, 0, 0x0e, 0, 1, 10, 0xff, 0x07}
	binary.LittleEndian.PutUint16(d[2:], uint16(len(d)))
	return d
}

func str(s string) []byte {
	u := utf16.Encode([]rune(s))
	d := []byte{uint8(2 + 2*len(u)), dtString}
	for _, c := range u {
		d = append(d, uint8(c), uint8(c>>8))
	}
	return d
}

func (g *Gadget) Control(ctx context.Context, s usbip.Setup, out []byte) ([]byte, error) {
	if s.RequestType&0x60 != 0 {
		return g.Function.ClassRequest(ctx, s, out)
	}
	switch s.Request {
	case reqGetDescriptor:
		switch s.Value >> 8 {
		case dtDevice:
			return g.deviceDescriptor(), nil
		case dtConfig:
			return g.configDescriptor(), nil
		case dtBOS:
			if g.super() {
				return g.bos(), nil
			}
		case dtQualifier:
			if !g.super() {
				return []byte{10, dtQualifier, 0, 2, g.Class, g.SubClass, g.Proto, 64, 1, 0}, nil
			}
		case dtString:
			switch s.Value & 0xff {
			case 0:
				return []byte{4, dtString, 0x09, 0x04}, nil
			case 1:
				return str(g.Manufacturer), nil
			case 2:
				return str(g.Product), nil
			case 3:
				return str(g.Serial), nil
			default:
				if i := int(s.Value&0xff) - 4; i < len(g.Strings) {
					return str(g.Strings[i]), nil
				}
			}
		}
		return nil, usbip.ErrStall
	case reqSetConfig:
		g.config = uint8(s.Value)
		return nil, nil
	case reqGetConfig:
		return []byte{g.config}, nil
	case reqGetStatus:
		return []byte{0, 0}, nil
	case reqGetInterface:
		return []byte{0}, nil
	case reqSetInterface, reqClearFeature, reqSetFeature, reqSetSel, reqSetIsochDelay:
		return nil, nil
	}
	return nil, usbip.ErrStall
}

func (g *Gadget) Transfer(ctx context.Context, ep uint8, in bool, out []byte, length int) ([]byte, error) {
	return g.Function.Transfer(ctx, ep, in, out, length)
}
