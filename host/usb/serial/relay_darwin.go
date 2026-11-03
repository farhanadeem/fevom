package serial

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"fev/proto/serialfwd"
)

const iossiospeed = 0x80085402

const fionread = 0x4004667f

var iflags = [][2]uint64{
	{serialfwd.LIGNBRK, unix.IGNBRK}, {serialfwd.LBRKINT, unix.BRKINT}, {serialfwd.LIGNPAR, unix.IGNPAR},
	{serialfwd.LPARMRK, unix.PARMRK}, {serialfwd.LINPCK, unix.INPCK}, {serialfwd.LISTRIP, unix.ISTRIP},
	{serialfwd.LINLCR, unix.INLCR}, {serialfwd.LIGNCR, unix.IGNCR}, {serialfwd.LICRNL, unix.ICRNL},
	{serialfwd.LIXON, unix.IXON}, {serialfwd.LIXANY, unix.IXANY}, {serialfwd.LIXOFF, unix.IXOFF},
	{serialfwd.LIMAXBEL, unix.IMAXBEL},
}
var oflags = [][2]uint64{
	{serialfwd.LOPOST, unix.OPOST}, {serialfwd.LONLCR, unix.ONLCR}, {serialfwd.LOCRNL, unix.OCRNL},
	{serialfwd.LONOCR, unix.ONOCR}, {serialfwd.LONLRET, unix.ONLRET},
}
var cflags = [][2]uint64{
	{serialfwd.LCSTOPB, unix.CSTOPB}, {serialfwd.LCREAD, unix.CREAD}, {serialfwd.LPARENB, unix.PARENB},
	{serialfwd.LPARODD, unix.PARODD}, {serialfwd.LHUPCL, unix.HUPCL}, {serialfwd.LCLOCAL, unix.CLOCAL},
	{serialfwd.LCRTSCTS, unix.CRTSCTS},
}
var lflags = [][2]uint64{
	{serialfwd.LISIG, unix.ISIG}, {serialfwd.LICANON, unix.ICANON}, {serialfwd.LECHO, unix.ECHO},
	{serialfwd.LECHOE, unix.ECHOE}, {serialfwd.LECHOK, unix.ECHOK}, {serialfwd.LECHONL, unix.ECHONL},
	{serialfwd.LNOFLSH, unix.NOFLSH}, {serialfwd.LTOSTOP, unix.TOSTOP}, {serialfwd.LECHOCTL, unix.ECHOCTL},
	{serialfwd.LECHOKE, unix.ECHOKE}, {serialfwd.LIEXTEN, unix.IEXTEN},
}
var ccs = [][2]int{
	{serialfwd.LVINTR, unix.VINTR}, {serialfwd.LVQUIT, unix.VQUIT}, {serialfwd.LVERASE, unix.VERASE},
	{serialfwd.LVKILL, unix.VKILL}, {serialfwd.LVEOF, unix.VEOF}, {serialfwd.LVSTART, unix.VSTART},
	{serialfwd.LVSTOP, unix.VSTOP}, {serialfwd.LVSUSP, unix.VSUSP}, {serialfwd.LVEOL, unix.VEOL},
	{serialfwd.LVREPRINT, unix.VREPRINT}, {serialfwd.LVWERASE, unix.VWERASE}, {serialfwd.LVLNEXT, unix.VLNEXT},
	{serialfwd.LVEOL2, unix.VEOL2},
}

func mapBits(v uint32, table [][2]uint64) uint64 {
	var out uint64
	for _, m := range table {
		if uint64(v)&m[0] != 0 {
			out |= m[1]
		}
	}
	return out
}

func MacTermios(t serialfwd.Termios2) (unix.Termios, uint32) {
	var m unix.Termios
	m.Iflag = mapBits(t.Iflag, iflags)
	m.Oflag = mapBits(t.Oflag, oflags)
	m.Cflag = mapBits(t.Cflag, cflags)
	switch t.Cflag & serialfwd.LCSIZE {
	case serialfwd.LCS5:
		m.Cflag |= unix.CS5
	case serialfwd.LCS6:
		m.Cflag |= unix.CS6
	case serialfwd.LCS7:
		m.Cflag |= unix.CS7
	default:
		m.Cflag |= unix.CS8
	}
	m.Lflag = mapBits(t.Lflag, lflags)
	for i := range m.Cc {
		m.Cc[i] = vdisable
	}
	for _, c := range ccs {
		if v := t.CC[c[0]]; v != 0 {
			m.Cc[c[1]] = v
		}
	}
	if t.Lflag&serialfwd.LICANON == 0 {
		m.Cc[unix.VLNEXT] = vdisable
	}
	m.Cc[unix.VMIN], m.Cc[unix.VTIME] = 1, 0
	return m, t.Speed()
}

const vdisable = 0xff

var standard = map[uint32]bool{0: true, 50: true, 75: true, 110: true, 134: true, 150: true, 200: true, 300: true, 600: true,
	1200: true, 1800: true, 2400: true, 4800: true, 9600: true, 19200: true, 38400: true, 57600: true, 115200: true, 230400: true}

func Apply(fd int, t serialfwd.Termios2, action int) error {
	m, speed := MacTermios(t)
	req := []uint{unix.TIOCSETA, unix.TIOCSETAW, unix.TIOCSETAF}[min(max(action, 0), 2)]
	if standard[speed] {
		m.Ispeed, m.Ospeed = uint64(speed), uint64(speed)
		return unix.IoctlSetTermios(fd, req, &m)
	}
	m.Ispeed, m.Ospeed = 9600, 9600
	if err := unix.IoctlSetTermios(fd, req, &m); err != nil {
		return err
	}
	s := uint64(speed)
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), iossiospeed, uintptr(unsafePointer(&s))); e != 0 {
		m.Ispeed, m.Ospeed = s, s
		return unix.IoctlSetTermios(fd, unix.TIOCSETA, &m)
	}
	return nil
}

func Relay(conn io.ReadWriteCloser, path string, logf func(string, ...any)) error {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		serialfwd.WriteFrame(conn, serialfwd.Closed, errnoBytes(err))
		return err
	}
	port := os.NewFile(uintptr(fd), path)
	defer port.Close()
	var wmu sync.Mutex
	send := func(typ byte, p []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		return serialfwd.WriteFrame(conn, typ, p)
	}
	go func() {
		buf := make([]byte, 16<<10)
		for {
			n, err := port.Read(buf)
			if n > 0 {
				if send(serialfwd.Data, buf[:n]) != nil {
					return
				}
			}
			if err != nil {
				send(serialfwd.Closed, errnoBytes(err))
				conn.Close()
				return
			}
		}
	}()
	answer := func(typ byte, p []byte, err error) error {
		if err != nil {
			return send(serialfwd.Error, errnoBytes(err))
		}
		return send(typ, p)
	}
	for {
		typ, p, err := serialfwd.ReadFrame(conn)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch typ {
		case serialfwd.Data:
			if _, err := port.Write(p); err != nil {
				return err
			}
		case serialfwd.Termios:
			t, err := serialfwd.ParseTermios2(p)
			action := 0
			if len(p) > serialfwd.TermiosLen {
				action = int(p[serialfwd.TermiosLen])
			}
			if err == nil {
				err = Apply(fd, t, action)
			}
			if logf != nil {
				logf("termios: speed %d cflag %#x lflag %#x: %v", t.Speed(), t.Cflag, t.Lflag, err)
			}
			answer(typ, nil, err)
		case serialfwd.Modem:
			if len(p) < 5 {
				return serialfwd.ErrFrame
			}
			bits := int(binary.LittleEndian.Uint32(p[1:]))
			var err error
			switch p[0] {
			case 0:
				err = unix.IoctlSetPointerInt(fd, unix.TIOCMSET, bits)
			case 1:
				err = unix.IoctlSetPointerInt(fd, unix.TIOCMBIS, bits)
			case 2:
				err = unix.IoctlSetPointerInt(fd, unix.TIOCMBIC, bits)
			}
			now, gerr := unix.IoctlGetInt(fd, unix.TIOCMGET)
			if err == nil {
				err = gerr
			}
			answer(typ, binary.LittleEndian.AppendUint32(nil, uint32(now)), err)
		case serialfwd.Flush:
			which := map[byte]int{0: 1, 1: 2, 2: 3}[p[0]]
			answer(typ, nil, unix.IoctlSetPointerInt(fd, unix.TIOCFLUSH, which))
		case serialfwd.Drain:
			_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.TIOCDRAIN, 0)
			answer(typ, nil, errnoOrNil(e))
		case serialfwd.Break:
			var e unix.Errno
			switch p[0] {
			case 0:
				_, _, e = unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.TIOCCBRK, 0)
			case 1:
				_, _, e = unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.TIOCSBRK, 0)
			default:
				if _, _, e = unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.TIOCSBRK, 0); e == 0 {
					time.Sleep(250 * time.Millisecond)
					_, _, e = unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.TIOCCBRK, 0)
				}
			}
			answer(typ, nil, errnoOrNil(e))
		case serialfwd.Queue:
			in, err := unix.IoctlGetInt(fd, fionread)
			out, _ := unix.IoctlGetInt(fd, unix.TIOCOUTQ)
			b := binary.LittleEndian.AppendUint32(nil, uint32(in))
			answer(typ, binary.LittleEndian.AppendUint32(b, uint32(out)), err)
		}
	}
}

func errnoOrNil(e unix.Errno) error {
	if e == 0 {
		return nil
	}
	return e
}

var linuxErrno = map[unix.Errno]uint32{unix.ENOENT: 2, unix.EIO: 5, unix.ENXIO: 6, unix.EACCES: 13, unix.EBUSY: 16,
	unix.ENODEV: 19, unix.EINVAL: 22, unix.ENOTTY: 25, unix.EPERM: 1}

func errnoBytes(err error) []byte {
	n := uint32(5)
	var e unix.Errno
	if errors.As(err, &e) {
		if v, ok := linuxErrno[e]; ok {
			n = v
		}
	}
	return binary.LittleEndian.AppendUint32(nil, n)
}
