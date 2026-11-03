package privhelper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"

	api "fev/proto/privhelper"
	"fev/proto/usbip"
)

type USB interface {
	Device(registryID uint64) (USBDevice, error)
	Ask(ctx context.Context, title, message, yes, no string) (bool, error)
	Unmount(registryID uint64) error
	Capture(registryID uint64) (CapturedUSB, error)
}

type USBDevice struct {
	HostDevice bool
	Vendor     uint16
	Product    uint16
	Serial     string
	Location   uint32
	Name       string
	Speed      string
	Class      uint8
	Interfaces [][3]uint8
	BuiltIn    bool
}

type CapturedUSB interface {
	usbip.Device
	Gone() <-chan struct{}
	Close() error
}

func (s *Server) usbConsentFile() string { return s.path(api.USBConsentPath) }

type usbConsent struct {
	Allowed map[string]string `json:"allowed"`
}

func usbIdentity(d USBDevice) string {
	if d.Serial != "" {
		return fmt.Sprintf("%04x:%04x:%s", d.Vendor, d.Product, d.Serial)
	}
	return fmt.Sprintf("%04x:%04x@%08x", d.Vendor, d.Product, d.Location)
}

func askEveryTime(d USBDevice) bool {
	for _, i := range d.Interfaces {
		if i[0] == 3 && i[1] == 1 && (i[2] == 1 || i[2] == 2) {
			return true
		}
		if i[0] == 8 {
			return true
		}
	}
	return d.Class == 8
}

const usbCaptureDeadline = 2 * time.Minute

const usbAskTimeout = 90 * time.Second

var consentMu sync.Mutex

func (s *Server) usbCapture(ctx context.Context, p api.USBCaptureParams) (api.USBCaptured, int, func(bool), error) {
	if s.usb == nil {
		return api.USBCaptured{}, -1, nil, &api.Error{Code: api.CodeNotImplemented, Message: "usb.capture is not served by this helper"}
	}
	if err := api.CheckUSBCapture(p); err != nil {
		return api.USBCaptured{}, -1, nil, err
	}
	d, err := s.usb.Device(p.RegistryID)
	if err != nil {
		return api.USBCaptured{}, -1, nil, api.Refusal{Arg: "registry_id", Value: fmt.Sprint(p.RegistryID), Reason: "no such device: " + err.Error()}
	}
	switch {
	case !d.HostDevice:
		return api.USBCaptured{}, -1, nil, api.Refusal{Arg: "registry_id", Value: fmt.Sprint(p.RegistryID), Reason: "the entry is not a USB device"}
	case d.Vendor != p.Vendor || d.Product != p.Product || d.Serial != p.Serial || d.Location != p.Location:
		return api.USBCaptured{}, -1, nil, api.Refusal{Arg: "registry_id", Value: fmt.Sprint(p.RegistryID), Reason: fmt.Sprintf("the entry is %04x:%04x serial %q at %#x, not the device named", d.Vendor, d.Product, d.Serial, d.Location)}
	case d.Class == 9:
		return api.USBCaptured{}, -1, nil, api.Refusal{Arg: "registry_id", Value: fmt.Sprint(p.RegistryID), Reason: "a hub is never taken: the devices behind it are, each"}
	case d.BuiltIn:
		return api.USBCaptured{}, -1, nil, api.Refusal{Arg: "registry_id", Value: fmt.Sprint(p.RegistryID), Reason: "a device built into the Mac is never taken"}
	}
	name := d.Name
	if name == "" {
		name = fmt.Sprintf("USB device %04x:%04x", d.Vendor, d.Product)
	}
	asked := false
	id := usbIdentity(d)
	every := askEveryTime(d)
	if every || !s.consented(id) {
		actx, cancel := context.WithTimeout(ctx, usbAskTimeout)
		yes, err := s.usb.Ask(actx, "Give “"+name+"” to Linux?",
			"Fevom asks to take this USB device from macOS for its Linux machines and containers. macOS cannot use it until it is given back.",
			"Give to Linux", "Keep on the Mac")
		cancel()
		if ctx.Err() != nil {
			return api.USBCaptured{}, -1, nil, errCallerLeft
		}
		if err != nil {
			return api.USBCaptured{}, -1, nil, fmt.Errorf("asking the console user: %w", err)
		}
		if !yes {
			return api.USBCaptured{}, -1, nil, api.Refusal{Arg: "registry_id", Value: fmt.Sprint(p.RegistryID), Reason: "the Mac's user kept " + name + " on the Mac"}
		}
		asked = true
		if !every {
			if err := s.consent(id); err != nil {
				s.logf("usb.capture: the consent for %s was not kept: %v", id, err)
			}
		}
	}
	if ctx.Err() != nil {
		return api.USBCaptured{}, -1, nil, errCallerLeft
	}
	if hasStorage(d) {
		if err := s.usb.Unmount(p.RegistryID); err != nil {
			return api.USBCaptured{}, -1, nil, api.Refusal{Arg: "registry_id", Value: fmt.Sprint(p.RegistryID), Reason: name + "'s volumes were not unmounted: " + err.Error()}
		}
	}
	if ctx.Err() != nil {
		return api.USBCaptured{}, -1, nil, errCallerLeft
	}
	captured, err := s.usb.Capture(p.RegistryID)
	if err != nil {
		return api.USBCaptured{}, -1, nil, fmt.Errorf("capture %s: %w", name, err)
	}
	if cd, ok := captured.(*capturedDevice); ok {
		cd.logf = func(format string, args ...any) { s.logf("usb.capture: %s: "+format, append([]any{name}, args...)...) }
	}
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		captured.Close()
		return api.USBCaptured{}, -1, nil, err
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	f := os.NewFile(uintptr(fds[0]), "usb stream")
	ours, err := net.FileConn(f)
	f.Close()
	if err != nil {
		syscall.Close(fds[1])
		captured.Close()
		return api.USBCaptured{}, -1, nil, err
	}
	serve := func(served bool) {
		if !served {
			ours.Close()
			captured.Close()
			s.logf("usb.capture: %s given back to macOS (the caller did not take the stream)", name)
			return
		}
		s.logf("usb.capture: %s (%s) is Linux's", name, id)
		done := make(chan error, 1)
		go func() { done <- usbip.Serve(ours, captured, nil) }()
		var why string
		select {
		case err := <-done:
			why = fmt.Sprint("the stream ended: ", err)
		case <-captured.Gone():
			why = "the device left the Mac"
		}
		ours.Close()
		captured.Close()
		s.logf("usb.capture: %s given back to macOS (%s)", name, why)
	}
	return api.USBCaptured{Name: name, Speed: d.Speed, Asked: asked}, fds[1], serve, nil
}

func (s *Server) consented(id string) bool {
	consentMu.Lock()
	defer consentMu.Unlock()
	c := s.readConsent()
	_, ok := c.Allowed[id]
	return ok
}

func (s *Server) readConsent() usbConsent {
	c := usbConsent{Allowed: map[string]string{}}
	b, err := os.ReadFile(s.usbConsentFile())
	if err == nil {
		json.Unmarshal(b, &c)
	}
	if c.Allowed == nil {
		c.Allowed = map[string]string{}
	}
	return c
}

func (s *Server) consent(id string) error {
	consentMu.Lock()
	defer consentMu.Unlock()
	c := s.readConsent()
	c.Allowed[id] = s.now().UTC().Format(time.RFC3339)
	keys := make([]string, 0, len(c.Allowed))
	for k := range c.Allowed {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	path := s.usbConsentFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

var errCallerLeft = errors.New("the caller went before the device was taken")

var errNoConsole = errors.New("no user is logged in at the console")

func hasStorage(d USBDevice) bool {
	if d.Class == 8 {
		return true
	}
	for _, i := range d.Interfaces {
		if i[0] == 8 {
			return true
		}
	}
	return false
}
