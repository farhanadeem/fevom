package gadget

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"

	"fev/proto/usbip"
)

type AR9271 struct {
	mu   sync.Mutex
	fw   []byte
	done bool
}

const (
	ar9271Download     = 0x30
	ar9271DownloadDone = 0x31
	ar9271FirmwareAddr = 0x501000
)

func NewAR9271() (*Gadget, *AR9271) {
	a := &AR9271{}
	return &Gadget{
		Speed: usbip.SpeedHigh, VID: 0x0cf3, PID: 0x9271, BCD: 0x0108,
		Class: 0xff, Manufacturer: "fev", Product: "fev test AR9271", Serial: "12345",
		Interfaces: []Interface{{Class: 0xff, Endpoints: []Endpoint{
			{Addr: 0x01, Attr: 2, MaxPacket: 512},
			{Addr: 0x82, Attr: 2, MaxPacket: 512},
			{Addr: 0x83, Attr: 3, MaxPacket: 64, Interval: 1},
			{Addr: 0x04, Attr: 3, MaxPacket: 64, Interval: 1},
		}}},
		Function: a,
	}, a
}

func (a *AR9271) ClassRequest(_ context.Context, s usbip.Setup, out []byte) ([]byte, error) {
	if s.RequestType != 0x40 {
		return nil, usbip.ErrStall
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch s.Request {
	case ar9271Download:
		if off := int(s.Value)<<8 - ar9271FirmwareAddr; off == len(a.fw) {
			a.fw = append(a.fw, out...)
			return nil, nil
		}
		return nil, usbip.ErrStall
	case ar9271DownloadDone:
		a.done = true
		return nil, nil
	}
	return nil, usbip.ErrStall
}

func (a *AR9271) Transfer(ctx context.Context, ep uint8, in bool, out []byte, length int) ([]byte, error) {
	if !in {
		return nil, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (a *AR9271) Firmware() (string, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.done {
		return "", 0
	}
	sum := sha256.Sum256(a.fw)
	return hex.EncodeToString(sum[:]), len(a.fw)
}
