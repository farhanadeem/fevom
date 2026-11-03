package usb

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"

	"fev/proto/jsonrpc"
	priv "fev/proto/privhelper"
)

type Helper interface {
	Call(ctx context.Context, method string, params, result any) (*os.File, error)
}

type Mac struct {
	Helper func() Helper
}

func (m Mac) List() ([]Device, error) { return List() }

func (m Mac) Watch(changed func()) (func(), error) { return watch(changed) }

func (m Mac) Open(ctx context.Context, d Device) (net.Conn, error) {
	var h Helper
	if m.Helper != nil {
		h = m.Helper()
	}
	if h == nil {
		return nil, ErrNoHelper
	}
	var captured priv.USBCaptured
	f, err := h.Call(ctx, priv.MethodUSBCapture, priv.USBCaptureParams{
		RegistryID: d.RegistryID, Vendor: d.Vendor, Product: d.Product, Serial: d.Serial, Location: d.Location,
	}, &captured)
	if err != nil {
		var e *priv.Error
		if errors.As(err, &e) && (e.Code == jsonrpc.CodeMethodNotFound || e.Code == priv.CodeNotImplemented) {
			return nil, errors.New("the admin helper installed is older than this fev and cannot take USB devices: run sudo fev setup --admin")
		}
		return nil, err
	}
	if f == nil {
		return nil, errors.New("the admin helper's answer to usb.capture carried no stream")
	}
	defer f.Close()
	c, err := net.FileConn(f)
	if err != nil {
		return nil, fmt.Errorf("the helper's stream: %w", err)
	}
	return c, nil
}
