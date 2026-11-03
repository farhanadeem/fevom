package usbip

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	CmdSubmit = 0x00000001
	CmdUnlink = 0x00000002
	RetSubmit = 0x00000003
	RetUnlink = 0x00000004
)

const (
	DirOut = 0
	DirIn  = 1
)

const HeaderLen = 48

const IsoDescLen = 16

const MaxTransfer = 16 << 20

const MaxIsoPackets = 1024

const (
	SpeedLow   = 1
	SpeedFull  = 2
	SpeedHigh  = 3
	SpeedSuper = 5
	SpeedPlus  = 6
)

const (
	ENOENT     = 2
	ENOMEM     = 12
	EIO        = 5
	ENODEV     = 19
	EINVAL     = 22
	EPIPE      = 32
	EPROTO     = 71
	EOVERFLOW  = 75
	ECONNRESET = 104
	ESHUTDOWN  = 108
)

const (
	ShortNotOK = 0x0001
	IsoASAP    = 0x0002
	ZeroPacket = 0x0040
)

type IsoPacket struct {
	Offset       uint32
	Length       uint32
	ActualLength uint32
	Status       int32
}

type Submit struct {
	Seq        uint32
	DevID      uint32
	Dir        uint32
	EP         uint32
	Flags      uint32
	Length     uint32
	StartFrame int32
	NumPackets int32
	Interval   int32
	Setup      [8]byte
	Data       []byte
	Iso        []IsoPacket
}

type Unlink struct {
	Seq    uint32
	DevID  uint32
	Dir    uint32
	EP     uint32
	Victim uint32
}

var ErrProtocol = errors.New("usbip: protocol error")

func ReadCommand(r io.Reader) (any, error) {
	var h [HeaderLen]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return nil, err
	}
	be := binary.BigEndian
	cmd := be.Uint32(h[0:])
	switch cmd {
	case CmdSubmit:
		s := &Submit{
			Seq: be.Uint32(h[4:]), DevID: be.Uint32(h[8:]), Dir: be.Uint32(h[12:]), EP: be.Uint32(h[16:]),
			Flags: be.Uint32(h[20:]), Length: be.Uint32(h[24:]), StartFrame: int32(be.Uint32(h[28:])),
			NumPackets: int32(be.Uint32(h[32:])), Interval: int32(be.Uint32(h[36:])),
		}
		copy(s.Setup[:], h[40:48])
		if s.Dir > DirIn || s.EP > 15 || s.Length > MaxTransfer {
			return nil, fmt.Errorf("%w: submit dir %d ep %d length %d", ErrProtocol, s.Dir, s.EP, s.Length)
		}
		if s.NumPackets > MaxIsoPackets || s.NumPackets < -1 {
			return nil, fmt.Errorf("%w: %d isochronous packets", ErrProtocol, s.NumPackets)
		}
		if s.Dir == DirOut && s.Length > 0 {
			s.Data = make([]byte, s.Length)
			if _, err := io.ReadFull(r, s.Data); err != nil {
				return nil, err
			}
		}
		if s.NumPackets > 0 {
			b := make([]byte, int(s.NumPackets)*IsoDescLen)
			if _, err := io.ReadFull(r, b); err != nil {
				return nil, err
			}
			s.Iso = make([]IsoPacket, s.NumPackets)
			for i := range s.Iso {
				d := b[i*IsoDescLen:]
				s.Iso[i] = IsoPacket{be.Uint32(d), be.Uint32(d[4:]), be.Uint32(d[8:]), int32(be.Uint32(d[12:]))}
				if uint64(s.Iso[i].Offset)+uint64(s.Iso[i].Length) > uint64(s.Length) {
					return nil, fmt.Errorf("%w: packet %d past the buffer", ErrProtocol, i)
				}
			}
		}
		return s, nil
	case CmdUnlink:
		return &Unlink{Seq: be.Uint32(h[4:]), DevID: be.Uint32(h[8:]), Dir: be.Uint32(h[12:]), EP: be.Uint32(h[16:]), Victim: be.Uint32(h[20:])}, nil
	}
	return nil, fmt.Errorf("%w: command %#x", ErrProtocol, cmd)
}

type Reply struct {
	Seq        uint32
	Status     int32
	Data       []byte
	Actual     uint32
	StartFrame int32
	NumPackets int32
	ErrorCount int32
	Iso        []IsoPacket
}

func AppendReply(b []byte, r *Reply, in bool) []byte {
	var h [HeaderLen]byte
	be := binary.BigEndian
	be.PutUint32(h[0:], RetSubmit)
	be.PutUint32(h[4:], r.Seq)
	be.PutUint32(h[20:], uint32(r.Status))
	actual := r.Actual
	if in {
		actual = uint32(len(r.Data))
	}
	be.PutUint32(h[24:], actual)
	be.PutUint32(h[28:], uint32(r.StartFrame))
	be.PutUint32(h[32:], uint32(r.NumPackets))
	be.PutUint32(h[36:], uint32(r.ErrorCount))
	b = append(b, h[:]...)
	if in {
		b = append(b, r.Data...)
	}
	for _, p := range r.Iso {
		var d [IsoDescLen]byte
		be.PutUint32(d[0:], p.Offset)
		be.PutUint32(d[4:], p.Length)
		be.PutUint32(d[8:], p.ActualLength)
		be.PutUint32(d[12:], uint32(p.Status))
		b = append(b, d[:]...)
	}
	return b
}

func AppendUnlinkReply(b []byte, seq uint32, status int32) []byte {
	var h [HeaderLen]byte
	be := binary.BigEndian
	be.PutUint32(h[0:], RetUnlink)
	be.PutUint32(h[4:], seq)
	be.PutUint32(h[20:], uint32(status))
	return append(b, h[:]...)
}

func AppendSubmit(b []byte, s *Submit) []byte {
	var h [HeaderLen]byte
	be := binary.BigEndian
	be.PutUint32(h[0:], CmdSubmit)
	be.PutUint32(h[4:], s.Seq)
	be.PutUint32(h[8:], s.DevID)
	be.PutUint32(h[12:], s.Dir)
	be.PutUint32(h[16:], s.EP)
	be.PutUint32(h[20:], s.Flags)
	be.PutUint32(h[24:], s.Length)
	be.PutUint32(h[28:], uint32(s.StartFrame))
	be.PutUint32(h[32:], uint32(s.NumPackets))
	be.PutUint32(h[36:], uint32(s.Interval))
	copy(h[40:], s.Setup[:])
	b = append(b, h[:]...)
	if s.Dir == DirOut {
		b = append(b, s.Data...)
	}
	for _, p := range s.Iso {
		var d [IsoDescLen]byte
		be.PutUint32(d[0:], p.Offset)
		be.PutUint32(d[4:], p.Length)
		b = append(b, d[:]...)
	}
	return b
}

func AppendUnlink(b []byte, u *Unlink) []byte {
	var h [HeaderLen]byte
	be := binary.BigEndian
	be.PutUint32(h[0:], CmdUnlink)
	be.PutUint32(h[4:], u.Seq)
	be.PutUint32(h[8:], u.DevID)
	be.PutUint32(h[12:], u.Dir)
	be.PutUint32(h[16:], u.EP)
	be.PutUint32(h[20:], u.Victim)
	return append(b, h[:]...)
}

func ReadReply(r io.Reader, in func(seq uint32) (bool, int32)) (cmd uint32, rep *Reply, err error) {
	var h [HeaderLen]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	be := binary.BigEndian
	cmd = be.Uint32(h[0:])
	rep = &Reply{Seq: be.Uint32(h[4:]), Status: int32(be.Uint32(h[20:]))}
	if cmd == RetUnlink {
		return cmd, rep, nil
	}
	if cmd != RetSubmit {
		return 0, nil, fmt.Errorf("%w: reply %#x", ErrProtocol, cmd)
	}
	rep.Actual = be.Uint32(h[24:])
	rep.StartFrame = int32(be.Uint32(h[28:]))
	rep.NumPackets = int32(be.Uint32(h[32:]))
	rep.ErrorCount = int32(be.Uint32(h[36:]))
	isIn, _ := in(rep.Seq)
	if rep.Actual > MaxTransfer {
		return 0, nil, fmt.Errorf("%w: reply length %d", ErrProtocol, rep.Actual)
	}
	if isIn && rep.Actual > 0 {
		rep.Data = make([]byte, rep.Actual)
		if _, err := io.ReadFull(r, rep.Data); err != nil {
			return 0, nil, err
		}
	}
	if rep.NumPackets > 0 && rep.NumPackets <= MaxIsoPackets {
		b := make([]byte, int(rep.NumPackets)*IsoDescLen)
		if _, err := io.ReadFull(r, b); err != nil {
			return 0, nil, err
		}
		rep.Iso = make([]IsoPacket, rep.NumPackets)
		for i := range rep.Iso {
			d := b[i*IsoDescLen:]
			rep.Iso[i] = IsoPacket{be.Uint32(d), be.Uint32(d[4:]), be.Uint32(d[8:]), int32(be.Uint32(d[12:]))}
		}
	}
	return cmd, rep, nil
}
