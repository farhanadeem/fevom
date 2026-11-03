package gadget

import (
	"context"
	"encoding/binary"
	"io"
	"os"
	"sync"

	"fev/proto/usbip"
)

type Storage struct {
	f      *os.File
	blocks uint64

	mu     sync.Mutex
	wake   chan struct{}
	phase  int
	tag    uint32
	want   uint32
	done   uint32
	status uint8
	sense  [3]uint8
	off    int64
	left   uint32
	reply  []byte
	csw    []byte
}

const (
	phaseCBW = iota
	phaseIn
	phaseOut
	phaseCSW
)

const blockSize = 512

func NewStorage(f *os.File, speed int) (*Gadget, *Storage, error) {
	st, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	s := &Storage{f: f, blocks: uint64(st.Size()) / blockSize, wake: make(chan struct{})}
	pid := uint16(0x0002)
	return &Gadget{
		Speed: speed, VID: 0x1209, PID: pid, BCD: 0x0100,
		Manufacturer: "fev", Product: "fev test drive", Serial: "FEVMSC000001",
		Interfaces: []Interface{{Class: 8, SubClass: 6, Protocol: 0x50,
			Endpoints: []Endpoint{{Addr: 0x81, Attr: 2, MaxPacket: 512}, {Addr: 0x02, Attr: 2, MaxPacket: 512}}}},
		Function: s,
	}, s, nil
}

func (s *Storage) ClassRequest(_ context.Context, r usbip.Setup, _ []byte) ([]byte, error) {
	switch r.Request {
	case 0xfe:
		return []byte{0}, nil
	case 0xff:
		s.mu.Lock()
		s.phase = phaseCBW
		s.mu.Unlock()
		return nil, nil
	}
	return nil, usbip.ErrStall
}

func (s *Storage) signal() {
	close(s.wake)
	s.wake = make(chan struct{})
}

func (s *Storage) Transfer(ctx context.Context, ep uint8, in bool, out []byte, length int) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !in {
		switch s.phase {
		case phaseCBW:
			s.command(out)
		case phaseOut:
			n := min(uint32(len(out)), s.want-s.done)
			if s.left > 0 {
				w := min(n, s.left)
				if _, err := s.f.WriteAt(out[:w], s.off); err != nil {
					s.fail(3, 0x0c, 0)
				}
				s.off += int64(w)
				s.left -= w
			}
			s.done += n
			if s.done >= s.want {
				s.finish()
			}
		default:
			return nil, usbip.ErrStall
		}
		s.signal()
		return nil, nil
	}
	for s.phase != phaseIn && s.phase != phaseCSW {
		wake := s.wake
		s.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			s.mu.Lock()
			return nil, ctx.Err()
		}
		s.mu.Lock()
	}
	if s.phase == phaseCSW {
		b := s.csw
		s.phase = phaseCBW
		return b, nil
	}
	n := uint32(length)
	var b []byte
	if s.left > 0 {
		n = min(n, s.left)
		b = make([]byte, n)
		if _, err := s.f.ReadAt(b, s.off); err != nil && err != io.EOF {
			s.fail(3, 0x11, 0)
		}
		s.off += int64(n)
		s.left -= n
	} else {
		n = min(n, uint32(len(s.reply)))
		b = s.reply[:n]
		s.reply = s.reply[n:]
	}
	s.done += uint32(len(b))
	if s.left == 0 && len(s.reply) == 0 || len(b) < length || s.done >= s.want {
		s.finish()
	}
	return b, nil
}

func (s *Storage) fail(key, asc, ascq uint8) {
	s.status = 1
	s.sense = [3]uint8{key, asc, ascq}
}

func (s *Storage) finish() {
	csw := make([]byte, 13)
	binary.LittleEndian.PutUint32(csw, 0x53425355)
	binary.LittleEndian.PutUint32(csw[4:], s.tag)
	if s.want > s.done {
		binary.LittleEndian.PutUint32(csw[8:], s.want-s.done)
	}
	csw[12] = s.status
	s.csw = csw
	s.phase = phaseCSW
}

func (s *Storage) command(cbw []byte) {
	if len(cbw) != 31 || binary.LittleEndian.Uint32(cbw) != 0x43425355 {
		return
	}
	s.tag = binary.LittleEndian.Uint32(cbw[4:])
	s.want = binary.LittleEndian.Uint32(cbw[8:])
	dirIn := cbw[12]&0x80 != 0
	cdb := cbw[15 : 15+min(int(cbw[14]&0x1f), 16)]
	s.done, s.left, s.reply, s.status = 0, 0, nil, 0
	if len(cdb) == 0 {
		s.fail(5, 0x20, 0)
	} else {
		s.scsi(cdb)
	}
	switch {
	case s.want == 0:
		s.finish()
	case dirIn:
		s.phase = phaseIn
	default:
		s.phase = phaseOut
	}
}

func (s *Storage) scsi(cdb []byte) {
	be := binary.BigEndian
	ok := func() { s.sense = [3]uint8{} }
	switch cdb[0] {
	case 0x00, 0x1e, 0x1b, 0x2f:
		ok()
	case 0x03:
		b := make([]byte, 18)
		b[0], b[2], b[7], b[12], b[13] = 0x70, s.sense[0], 10, s.sense[1], s.sense[2]
		s.reply = b
		s.sense = [3]uint8{}
	case 0x12:
		if cdb[1]&1 != 0 {
			s.fail(5, 0x24, 0)
			return
		}
		b := make([]byte, 36)
		b[1], b[2], b[3], b[4] = 0x80, 0x06, 0x02, 31
		copy(b[8:], "fev     ")
		copy(b[16:], "test drive      ")
		copy(b[32:], "1.0 ")
		s.reply = b
		ok()
	case 0x1a:
		s.reply = []byte{3, 0, 0, 0}
		ok()
	case 0x5a:
		s.reply = []byte{0, 6, 0, 0, 0, 0, 0, 0}
		ok()
	case 0x23:
		b := make([]byte, 12)
		b[3] = 8
		be.PutUint32(b[4:], uint32(s.blocks))
		b[8] = 2
		be.PutUint32(b[8:], be.Uint32(b[8:])|blockSize)
		s.reply = b
		ok()
	case 0x25:
		b := make([]byte, 8)
		be.PutUint32(b, uint32(s.blocks-1))
		be.PutUint32(b[4:], blockSize)
		s.reply = b
		ok()
	case 0x28, 0x2a:
		if len(cdb) < 10 {
			s.fail(5, 0x24, 0)
			return
		}
		lba, n := uint64(be.Uint32(cdb[2:])), uint64(be.Uint16(cdb[7:]))
		if lba+n > s.blocks {
			s.fail(5, 0x21, 0)
			return
		}
		s.off, s.left = int64(lba*blockSize), uint32(n*blockSize)
		ok()
	case 0x35:
		if err := s.f.Sync(); err != nil {
			s.fail(3, 0x0c, 0)
			return
		}
		ok()
	default:
		s.fail(5, 0x20, 0)
	}
}
