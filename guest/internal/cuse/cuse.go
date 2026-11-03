//go:build linux

package cuse

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

const (
	opOpen      = 14
	opRead      = 15
	opWrite     = 16
	opRelease   = 18
	opFsync     = 20
	opFlush     = 25
	opInterrupt = 36
	opIoctl     = 39
	opPoll      = 40
	opCuseInit  = 4096

	inHeaderLen  = 40
	outHeaderLen = 16

	cuseUnrestrictedIoctl = 1 << 0
	ioctlRetry            = 1 << 2
	pollScheduleNotify    = 1 << 0
	notifyPoll            = 1
	fopenDirectIO         = 1 << 0
	fopenNonseekable      = 1 << 2
)

type Errno = unix.Errno

type Handle interface {
	Read(ctx context.Context, size int, nonblock bool) ([]byte, error)
	Write(ctx context.Context, b []byte, nonblock bool) (int, error)
	IoctlSizes(cmd uint32) (in, out int, ok bool)
	Ioctl(ctx context.Context, cmd uint32, arg uint64, in []byte) (result int32, out []byte, err error)
	Poll(wake func()) (revents uint32)
	Release()
}

type Device interface {
	Open(flags uint32) (Handle, error)
}

type Server struct {
	f    *os.File
	dev  Device
	wmu  sync.Mutex
	mu   sync.Mutex
	fhs  map[uint64]Handle
	next uint64
	reqs map[uint64]pending
	proc string
}

type pending struct {
	cancel context.CancelFunc
	pid    uint32
}

func Serve(ctx context.Context, name string, dev Device) error {
	f, err := os.OpenFile("/dev/cuse", os.O_RDWR, 0)
	if err != nil {
		return err
	}
	s := &Server{f: f, dev: dev, fhs: map[uint64]Handle{}, reqs: map[uint64]pending{}, proc: "/proc"}
	stop := context.AfterFunc(ctx, func() { f.Close() })
	defer stop()
	defer f.Close()
	buf := make([]byte, 1<<20+4096)
	for {
		n, err := f.Read(buf)
		if err != nil {
			if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.EINTR) {
				continue
			}
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if n < inHeaderLen {
			return fmt.Errorf("cuse: a request of %d bytes", n)
		}
		req := append([]byte(nil), buf[:n]...)
		le := binary.LittleEndian
		op, unique := le.Uint32(req[4:]), le.Uint64(req[8:])
		body := req[inHeaderLen:]
		switch op {
		case opCuseInit:
			if err := s.init(unique, body, name); err != nil {
				return err
			}
		case opInterrupt:
			if len(body) >= 8 {
				victim := le.Uint64(body)
				s.mu.Lock()
				p, ok := s.reqs[victim]
				s.mu.Unlock()
				if ok && dying(s.proc, p.pid) {
					p.cancel()
				}
			}
		default:
			rctx, cancel := context.WithCancel(ctx)
			s.mu.Lock()
			s.reqs[unique] = pending{cancel: cancel, pid: le.Uint32(req[32:])}
			s.mu.Unlock()
			go func() {
				s.handle(rctx, op, unique, body)
				s.mu.Lock()
				delete(s.reqs, unique)
				s.mu.Unlock()
				cancel()
			}()
		}
	}
}

func (s *Server) reply(unique uint64, errno Errno, parts ...[]byte) {
	n := outHeaderLen
	for _, p := range parts {
		n += len(p)
	}
	b := make([]byte, outHeaderLen, n)
	binary.LittleEndian.PutUint32(b, uint32(n))
	binary.LittleEndian.PutUint32(b[4:], uint32(-int32(errno)))
	binary.LittleEndian.PutUint64(b[8:], unique)
	for _, p := range parts {
		b = append(b, p...)
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.f.Write(b)
}

func (s *Server) init(unique uint64, body []byte, name string) error {
	if len(body) < 16 {
		return errors.New("cuse: short init")
	}
	le := binary.LittleEndian
	major, minor := le.Uint32(body), le.Uint32(body[4:])
	if major != 7 || minor < 11 {
		return fmt.Errorf("cuse: kernel protocol %d.%d", major, minor)
	}
	out := make([]byte, 72)
	le.PutUint32(out, 7)
	le.PutUint32(out[4:], minor)
	le.PutUint32(out[12:], cuseUnrestrictedIoctl)
	le.PutUint32(out[16:], 64<<10)
	le.PutUint32(out[20:], 64<<10)
	s.reply(unique, 0, out, []byte("DEVNAME="+name+"\x00"))
	return nil
}

func dying(proc string, pid uint32) bool {
	b, err := os.ReadFile(fmt.Sprintf("%s/%d/status", proc, pid))
	if err != nil {
		return true
	}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok || (k != "SigPnd" && k != "ShdPnd") {
			continue
		}
		mask, err := strconv.ParseUint(strings.TrimSpace(v), 16, 64)
		if err == nil && mask&(1<<(unix.SIGKILL-1)) != 0 {
			return true
		}
	}
	return false
}

func errnoOf(err error) Errno {
	var e Errno
	if errors.As(err, &e) {
		return e
	}
	if errors.Is(err, context.Canceled) {
		return unix.EINTR
	}
	return unix.EIO
}

func (s *Server) handle(ctx context.Context, op uint32, unique uint64, body []byte) {
	le := binary.LittleEndian
	fh := func() Handle {
		if len(body) < 8 {
			return nil
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.fhs[le.Uint64(body)]
	}
	switch op {
	case opOpen:
		flags := uint32(0)
		if len(body) >= 4 {
			flags = le.Uint32(body)
		}
		h, err := s.dev.Open(flags)
		if err != nil {
			s.reply(unique, errnoOf(err))
			return
		}
		s.mu.Lock()
		s.next++
		id := s.next
		s.fhs[id] = h
		s.mu.Unlock()
		out := make([]byte, 16)
		le.PutUint64(out, id)
		le.PutUint32(out[8:], fopenDirectIO|fopenNonseekable)
		s.reply(unique, 0, out)
	case opRead:
		h := fh()
		if h == nil || len(body) < 40 {
			s.reply(unique, unix.EBADF)
			return
		}
		size, flags := le.Uint32(body[16:]), le.Uint32(body[32:])
		b, err := h.Read(ctx, int(size), flags&unix.O_NONBLOCK != 0)
		if err != nil {
			s.reply(unique, errnoOf(err))
			return
		}
		s.reply(unique, 0, b)
	case opWrite:
		h := fh()
		if h == nil || len(body) < 40 {
			s.reply(unique, unix.EBADF)
			return
		}
		size, flags := le.Uint32(body[16:]), le.Uint32(body[32:])
		data := body[40:]
		if int(size) < len(data) {
			data = data[:size]
		}
		n, err := h.Write(ctx, data, flags&unix.O_NONBLOCK != 0)
		if err != nil && n == 0 {
			s.reply(unique, errnoOf(err))
			return
		}
		out := make([]byte, 8)
		le.PutUint32(out, uint32(n))
		s.reply(unique, 0, out)
	case opIoctl:
		s.ioctl(ctx, unique, body, fh())
	case opPoll:
		h := fh()
		if h == nil || len(body) < 24 {
			s.reply(unique, unix.EBADF)
			return
		}
		kh, flags := le.Uint64(body[8:]), le.Uint32(body[16:])
		var wake func()
		if flags&pollScheduleNotify != 0 {
			wake = func() { s.notifyPoll(kh) }
		}
		out := make([]byte, 8)
		le.PutUint32(out, h.Poll(wake))
		s.reply(unique, 0, out)
	case opRelease:
		if h := fh(); h != nil {
			s.mu.Lock()
			delete(s.fhs, le.Uint64(body))
			s.mu.Unlock()
			h.Release()
		}
		s.reply(unique, 0)
	case opFlush, opFsync:
		s.reply(unique, 0)
	default:
		s.reply(unique, unix.ENOSYS)
	}
}

func (s *Server) notifyPoll(kh uint64) {
	b := make([]byte, outHeaderLen+8)
	le := binary.LittleEndian
	le.PutUint32(b, uint32(len(b)))
	le.PutUint32(b[4:], notifyPoll)
	le.PutUint64(b[16:], kh)
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.f.Write(b)
}

func (s *Server) ioctl(ctx context.Context, unique uint64, body []byte, h Handle) {
	le := binary.LittleEndian
	if h == nil || len(body) < 32 {
		s.reply(unique, unix.EBADF)
		return
	}
	flags, cmd, arg := le.Uint32(body[8:]), le.Uint32(body[12:]), le.Uint64(body[16:])
	inSize, outSize := le.Uint32(body[24:]), le.Uint32(body[28:])
	in := body[32:]
	if flags&1 != 0 {
		s.reply(unique, unix.ENOTTY)
		return
	}
	want, give, ok := h.IoctlSizes(cmd)
	if !ok {
		s.reply(unique, unix.ENOTTY)
		return
	}
	if (want > 0 && int(inSize) < want) || (give > 0 && int(outSize) < give) {
		out := make([]byte, 16)
		le.PutUint32(out[4:], ioctlRetry)
		var iov []byte
		if want > 0 {
			le.PutUint32(out[8:], 1)
			iov = le.AppendUint64(le.AppendUint64(iov, arg), uint64(want))
		}
		if give > 0 {
			le.PutUint32(out[12:], 1)
			iov = le.AppendUint64(le.AppendUint64(iov, arg), uint64(give))
		}
		s.reply(unique, 0, out, iov)
		return
	}
	if len(in) > want {
		in = in[:want]
	}
	res, data, err := h.Ioctl(ctx, cmd, arg, in)
	if err != nil {
		s.reply(unique, errnoOf(err))
		return
	}
	out := make([]byte, 16)
	le.PutUint32(out, uint32(res))
	if len(data) > give {
		data = data[:give]
	}
	s.reply(unique, 0, out, data)
}
