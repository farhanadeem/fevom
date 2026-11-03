package serialfwd

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	Data    = 'D'
	Termios = 'T'
	Modem   = 'M'
	Flush   = 'F'
	Drain   = 'W'
	Break   = 'B'
	Queue   = 'Q'
	Error   = 'E'
	Closed  = 'C'
)

const MaxFrame = 64 << 10

const TermiosLen = 44

var ErrFrame = errors.New("serialfwd: bad frame")

func WriteFrame(w io.Writer, typ byte, payload []byte) error {
	if len(payload) > MaxFrame {
		return fmt.Errorf("%w: %d bytes", ErrFrame, len(payload))
	}
	b := make([]byte, 4+len(payload))
	b[0], b[1], b[2], b[3] = typ, byte(len(payload)>>16), byte(len(payload)>>8), byte(len(payload))
	copy(b[4:], payload)
	_, err := w.Write(b)
	return err
}

func ReadFrame(r io.Reader) (byte, []byte, error) {
	var h [4]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := int(h[1])<<16 | int(h[2])<<8 | int(h[3])
	if n > MaxFrame {
		return 0, nil, fmt.Errorf("%w: %d bytes", ErrFrame, n)
	}
	switch h[0] {
	case Data, Termios, Modem, Flush, Drain, Break, Queue, Error, Closed:
	default:
		return 0, nil, fmt.Errorf("%w: type %q", ErrFrame, h[0])
	}
	p := make([]byte, n)
	_, err := io.ReadFull(r, p)
	return h[0], p, err
}

type Termios2 struct {
	Iflag, Oflag, Cflag, Lflag uint32
	Line                       uint8
	CC                         [19]uint8
	Ispeed, Ospeed             uint32
}

func (t *Termios2) Marshal() []byte {
	b := make([]byte, TermiosLen)
	le := binary.LittleEndian
	le.PutUint32(b, t.Iflag)
	le.PutUint32(b[4:], t.Oflag)
	le.PutUint32(b[8:], t.Cflag)
	le.PutUint32(b[12:], t.Lflag)
	b[16] = t.Line
	copy(b[17:36], t.CC[:])
	le.PutUint32(b[36:], t.Ispeed)
	le.PutUint32(b[40:], t.Ospeed)
	return b
}

func ParseTermios2(b []byte) (Termios2, error) {
	if len(b) < TermiosLen {
		return Termios2{}, ErrFrame
	}
	le := binary.LittleEndian
	t := Termios2{Iflag: le.Uint32(b), Oflag: le.Uint32(b[4:]), Cflag: le.Uint32(b[8:]), Lflag: le.Uint32(b[12:]), Line: b[16], Ispeed: le.Uint32(b[36:]), Ospeed: le.Uint32(b[40:])}
	copy(t.CC[:], b[17:36])
	return t, nil
}

const (
	LIGNBRK   = 0x1
	LBRKINT   = 0x2
	LIGNPAR   = 0x4
	LPARMRK   = 0x8
	LINPCK    = 0x10
	LISTRIP   = 0x20
	LINLCR    = 0x40
	LIGNCR    = 0x80
	LICRNL    = 0x100
	LIXON     = 0x400
	LIXANY    = 0x800
	LIXOFF    = 0x1000
	LIMAXBEL  = 0x2000
	LOPOST    = 0x1
	LONLCR    = 0x4
	LOCRNL    = 0x8
	LONOCR    = 0x10
	LONLRET   = 0x20
	LCSIZE    = 0x30
	LCS5      = 0x0
	LCS6      = 0x10
	LCS7      = 0x20
	LCS8      = 0x30
	LCSTOPB   = 0x40
	LCREAD    = 0x80
	LPARENB   = 0x100
	LPARODD   = 0x200
	LHUPCL    = 0x400
	LCLOCAL   = 0x800
	LCBAUD    = 0x100f
	LBOTHER   = 0x1000
	LCRTSCTS  = 0x80000000
	LISIG     = 0x1
	LICANON   = 0x2
	LECHO     = 0x8
	LECHOE    = 0x10
	LECHOK    = 0x20
	LECHONL   = 0x40
	LNOFLSH   = 0x80
	LTOSTOP   = 0x100
	LECHOCTL  = 0x200
	LECHOKE   = 0x800
	LIEXTEN   = 0x8000
	LVINTR    = 0
	LVQUIT    = 1
	LVERASE   = 2
	LVKILL    = 3
	LVEOF     = 4
	LVTIME    = 5
	LVMIN     = 6
	LVSTART   = 8
	LVSTOP    = 9
	LVSUSP    = 10
	LVEOL     = 11
	LVREPRINT = 12
	LVWERASE  = 14
	LVLNEXT   = 15
	LVEOL2    = 16
)

var Bauds = map[uint32]uint32{
	0: 0, 1: 50, 2: 75, 3: 110, 4: 134, 5: 150, 6: 200, 7: 300, 8: 600, 9: 1200, 10: 1800, 11: 2400, 12: 4800,
	13: 9600, 14: 19200, 15: 38400, 0x1001: 57600, 0x1002: 115200, 0x1003: 230400, 0x1004: 460800,
	0x1005: 500000, 0x1006: 576000, 0x1007: 921600, 0x1008: 1000000, 0x1009: 1152000, 0x100a: 1500000,
	0x100b: 2000000, 0x100c: 2500000, 0x100d: 3000000, 0x100e: 3500000, 0x100f: 4000000,
}

func (t *Termios2) Speed() uint32 {
	code := t.Cflag & LCBAUD
	if code == LBOTHER {
		return t.Ospeed
	}
	return Bauds[code]
}
