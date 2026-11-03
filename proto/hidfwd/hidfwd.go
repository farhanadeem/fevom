package hidfwd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	InfoFrame   = 'I'
	Report      = 'R'
	ClosedFrame = 'C'
)

const MaxFrame = 4096

type Info struct {
	Name       string `json:"name"`
	Vendor     uint32 `json:"vendor"`
	Product    uint32 `json:"product"`
	Version    uint32 `json:"version"`
	Serial     string `json:"serial,omitempty"`
	Descriptor []byte `json:"descriptor"`
}

var ErrFrame = errors.New("hidfwd: bad frame")

func WriteFrame(w io.Writer, typ byte, p []byte) error {
	if len(p) > MaxFrame {
		return fmt.Errorf("%w: %d bytes", ErrFrame, len(p))
	}
	b := append([]byte{typ, byte(len(p) >> 8), byte(len(p))}, p...)
	_, err := w.Write(b)
	return err
}

func ReadFrame(r io.Reader) (byte, []byte, error) {
	var h [3]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := int(h[1])<<8 | int(h[2])
	if n > MaxFrame || (h[0] != InfoFrame && h[0] != Report && h[0] != ClosedFrame) {
		return 0, nil, fmt.Errorf("%w: %q of %d bytes", ErrFrame, h[0], n)
	}
	p := make([]byte, n)
	_, err := io.ReadFull(r, p)
	return h[0], p, err
}

func WriteInfo(w io.Writer, i Info) error {
	b, err := json.Marshal(i)
	if err != nil {
		return err
	}
	return WriteFrame(w, InfoFrame, b)
}

func ParseInfo(p []byte) (Info, error) {
	var i Info
	err := json.Unmarshal(p, &i)
	if err == nil && (len(i.Descriptor) == 0 || len(i.Descriptor) > 4096 || len(i.Name) > 127) {
		err = ErrFrame
	}
	return i, err
}

var FIDODescriptor = []byte{
	0x06, 0xd0, 0xf1,
	0x09, 0x01,
	0xa1, 0x01,
	0x09, 0x20, 0x15, 0x00, 0x26, 0xff, 0x00, 0x75, 0x08, 0x95, 0x40, 0x81, 0x02,
	0x09, 0x21, 0x15, 0x00, 0x26, 0xff, 0x00, 0x75, 0x08, 0x95, 0x40, 0x91, 0x02,
	0xc0,
}
