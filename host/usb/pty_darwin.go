package usb

import (
	"bytes"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

func loopbackPty() (string, error) {
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return "", err
	}
	fd := m.Fd()
	for _, req := range []uint{unix.TIOCPTYGRANT, unix.TIOCPTYUNLK} {
		if _, _, e := unix.Syscall(unix.SYS_IOCTL, fd, uintptr(req), 0); e != 0 {
			m.Close()
			return "", e
		}
	}
	name := make([]byte, 128)
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, fd, unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&name[0]))); e != 0 {
		m.Close()
		return "", e
	}
	slave := string(name[:bytes.IndexByte(name, 0)])
	hold, err := os.OpenFile(slave, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		m.Close()
		return "", err
	}
	go func() {
		defer hold.Close()
		buf := make([]byte, 16<<10)
		for {
			n, err := m.Read(buf)
			if err != nil {
				return
			}
			m.Write(buf[:n])
		}
	}()
	return slave, nil
}
