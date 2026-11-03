package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"

	"golang.org/x/sys/unix"

	api "fev/proto/agent"

	"fev/guest/agent"
	"fev/guest/internal/logbuf"
	"fev/guest/machines"
	"fev/guest/usb"
)

func newUSB(s *system) *usb.Manager {
	return usb.NewManager(usb.Options{
		Machines: func() []usb.Machine {
			var out []usb.Machine
			for _, m := range s.machines.Running() {
				out = append(out, usb.Machine{Name: m.Name, Group: m.Group, PID: m.PID, Isolated: m.Isolated})
			}
			return out
		},
		Notify: func(l api.USBList) {
			if link := s.host.Load(); link != nil {
				link.Notify(api.NotifyUSBChanged, l)
			}
		},
		Logf: func(format string, args ...any) { s.log.Logf(logbuf.Info, format, args...) },
		SerialDial: func(name string) func(ctx context.Context) (net.Conn, error) {
			return func(ctx context.Context) (net.Conn, error) {
				ours, theirs, err := socketPair()
				if err != nil {
					return nil, err
				}
				s.requests.Open(theirs, api.StreamRequest{Service: api.StreamSerial, Port: name}, nil, nil)
				return ours, nil
			}
		},
		DenyList: func(group string) (usb.DenyList, error) {
			d, err := machines.AttachDenyList(group)
			if err != nil {
				return nil, err
			}
			return denyList{d}, nil
		},
		FirmwareDir: func() (string, error) {
			vol, err := s.volume()
			if err != nil {
				return "", err
			}
			return vol.EnsureFirmwareSubvolume()
		},
		KeyDial: func(id string) func(ctx context.Context) (io.ReadWriteCloser, error) {
			return func(ctx context.Context) (io.ReadWriteCloser, error) {
				ours, theirs, err := socketPair()
				if err != nil {
					return nil, err
				}
				s.requests.Open(theirs, api.StreamRequest{Service: api.StreamKey, Port: id}, nil, nil)
				return ours, nil
			}
		},
	})
}

type denyList struct{ d *machines.DenyList }

func (l denyList) Set(nodes []usb.Node) error {
	devs := make([]machines.DeviceNumber, 0, len(nodes))
	for _, n := range nodes {
		devs = append(devs, machines.DeviceNumber{Block: n.Block, Major: n.Major, Minor: n.Minor})
	}
	return l.d.Set(devs)
}

func (l denyList) Close() error { return l.d.Close() }

func socketPair() (net.Conn, net.Conn, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	var conns [2]net.Conn
	for i, fd := range fds {
		f := os.NewFile(uintptr(fd), "serial stream")
		c, err := net.FileConn(f)
		f.Close()
		if err != nil {
			if i == 1 {
				conns[0].Close()
			} else {
				unix.Close(fds[1])
			}
			return nil, nil, err
		}
		conns[i] = c
	}
	return conns[0], conns[1], nil
}

func (s *system) SerialSet(names []string) ([]string, error) { return s.usb.SetSerial(names) }

func (s *system) KeysSet(keys []api.KeyInfo) ([]api.KeyNode, error) { return s.usb.SetKeys(keys) }

func (s *system) USBReserve(p api.USBAttachParams) (agent.USBAttacher, error) {
	r, err := s.usb.Reserve(p)
	if errors.Is(err, usb.ErrNoMachine) {
		return nil, fmt.Errorf("%v: %w", err, agent.ErrNoMachine)
	}
	if err != nil {
		return nil, err
	}
	return usbAttacher{r: r, devid: p.DevID}, nil
}

func (s *system) USBDetach(port int) error { return s.usb.Detach(port) }
func (s *system) USBList() api.USBList     { return s.usb.List() }

type usbAttacher struct {
	r     *usb.Reservation
	devid uint32
}

func (a usbAttacher) Attach(ctx context.Context, conn net.Conn) (api.USBPort, error) {
	return a.r.Attach(ctx, conn, a.devid)
}

func (a usbAttacher) Release() { a.r.Release() }
