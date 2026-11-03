package usb

import (
	"context"
	"errors"
	"fmt"
	"net"
)

type Source interface {
	List() ([]Device, error)
	Open(ctx context.Context, d Device) (net.Conn, error)
	Watch(changed func()) (stop func(), err error)
}

func DeviceID(loc uint32) string { return fmt.Sprintf("%08x", loc) }

var ErrNoHelper = errors.New("taking a USB device from macOS needs Fevom's admin helper: run sudo fev setup --admin")

func (d Device) GuestSpeed() string {
	switch d.Speed {
	case "low", "full", "high":
		return d.Speed
	case "super", "super-plus", "super-plus-x2":
		return "super"
	}
	return "high"
}

func (d Device) DevID() uint32 {
	return d.Location>>24<<16 | (d.Location>>4)&0xffff
}
