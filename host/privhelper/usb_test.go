package privhelper_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fev/host/privhelper"
	"fev/host/usb/gadget"
	api "fev/proto/privhelper"
	"fev/proto/usbip"
)

type fakeUSB struct {
	mu        sync.Mutex
	devices   map[uint64]privhelper.USBDevice
	answers   []bool
	asked     []string
	released  int
	captured  []*fakeCaptured
	unmounted []uint64
	busy      uint64
	wait      bool
	askEnded  error
}

type fakeCaptured struct {
	*gadget.Gadget
	u    *fakeUSB
	gone chan struct{}
	once sync.Once
}

func (c *fakeCaptured) Gone() <-chan struct{} { return c.gone }
func (c *fakeCaptured) Close() error {
	c.once.Do(func() {
		c.u.mu.Lock()
		c.u.released++
		c.u.mu.Unlock()
	})
	return nil
}

func (u *fakeUSB) Device(id uint64) (privhelper.USBDevice, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	d, ok := u.devices[id]
	if !ok {
		return d, errors.New("not in the registry")
	}
	return d, nil
}

func (u *fakeUSB) Ask(ctx context.Context, title, message, yes, no string) (bool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.asked = append(u.asked, title)
	if u.wait {
		u.mu.Unlock()
		<-ctx.Done()
		u.mu.Lock()
		u.askEnded = ctx.Err()
		return false, ctx.Err()
	}
	if len(u.answers) == 0 {
		return false, nil
	}
	a := u.answers[0]
	u.answers = u.answers[1:]
	return a, nil
}

func (u *fakeUSB) Unmount(id uint64) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if id == u.busy {
		return errors.New("The volume is in use")
	}
	u.unmounted = append(u.unmounted, id)
	return nil
}

func (u *fakeUSB) Capture(id uint64) (privhelper.CapturedUSB, error) {
	c := &fakeCaptured{Gadget: gadget.NewACM(usbip.SpeedHigh), u: u, gone: make(chan struct{})}
	u.mu.Lock()
	u.captured = append(u.captured, c)
	u.mu.Unlock()
	return c, nil
}

var serialPort = privhelper.USBDevice{HostDevice: true, Vendor: 0x1209, Product: 1, Serial: "FEVACM0001", Location: 0x01200000, Name: "fev test serial", Speed: "high",
	Class: 2, Interfaces: [][3]uint8{{2, 2, 1}, {10, 0, 0}}}

func captureParams(d privhelper.USBDevice, id uint64) api.USBCaptureParams {
	return api.USBCaptureParams{RegistryID: id, Vendor: d.Vendor, Product: d.Product, Serial: d.Serial, Location: d.Location}
}

func deviceDescriptor(t *testing.T, conn net.Conn) []byte {
	t.Helper()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	defer conn.SetDeadline(time.Time{})
	setup := [8]byte{0x80, 6, 0, 1}
	binary.LittleEndian.PutUint16(setup[6:], 18)
	if _, err := conn.Write(usbip.AppendSubmit(nil, &usbip.Submit{Seq: 1, Dir: usbip.DirIn, Length: 18, NumPackets: -1, Setup: setup})); err != nil {
		t.Fatal(err)
	}
	_, rep, err := usbip.ReadReply(conn, func(uint32) (bool, int32) { return true, 0 })
	if err != nil || rep.Status != 0 {
		t.Fatalf("the device descriptor: %+v %v", rep, err)
	}
	return rep.Data
}

func TestACaptureAsksOnceAndServesTheDeviceOnItsStream(t *testing.T) {
	u := &fakeUSB{devices: map[uint64]privhelper.USBDevice{0x1001: serialPort}, answers: []bool{true}}
	r := newRigUSB(t, nil, u)
	var got api.USBCaptured
	f, err := r.call(api.MethodUSBCapture, captureParams(serialPort, 0x1001), &got)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "fev test serial" || got.Speed != "high" || !got.Asked {
		t.Errorf("captured %+v", got)
	}
	conn, err := net.FileConn(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if d := deviceDescriptor(t, conn); len(d) != 18 || binary.LittleEndian.Uint16(d[8:]) != 0x1209 {
		t.Errorf("descriptor %x", d)
	}
	conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		u.mu.Lock()
		released := u.released
		u.mu.Unlock()
		if released == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the device was not given back when its stream ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
	b, err := os.ReadFile(filepath.Join(r.root, api.USBConsentPath))
	if err != nil {
		t.Fatal(err)
	}
	var consent struct{ Allowed map[string]string }
	if json.Unmarshal(b, &consent) != nil || consent.Allowed["1209:0001:FEVACM0001"] == "" {
		t.Errorf("the consent file: %s", b)
	}
	got = api.USBCaptured{}
	f, err = r.call(api.MethodUSBCapture, captureParams(serialPort, 0x1001), &got)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	u.mu.Lock()
	defer u.mu.Unlock()
	if got.Asked || len(u.asked) != 1 {
		t.Errorf("asked again: %+v, %d dialogs", got, len(u.asked))
	}
}

func TestDrivesKeyboardsAndMiceAreAskedEveryTime(t *testing.T) {
	drive := serialPort
	drive.Vendor, drive.Product, drive.Serial, drive.Class = 0x951, 0x1666, "E0D5", 0
	drive.Interfaces = [][3]uint8{{8, 6, 0x50}}
	keyboard := serialPort
	keyboard.Vendor, keyboard.Product, keyboard.Serial, keyboard.Class = 0x5ac, 0x24f, "", 0
	keyboard.Interfaces = [][3]uint8{{3, 1, 1}}
	mouse := serialPort
	mouse.Vendor, mouse.Product, mouse.Serial, mouse.Class = 0x46d, 0xc077, "", 0
	mouse.Interfaces = [][3]uint8{{3, 1, 2}}
	u := &fakeUSB{devices: map[uint64]privhelper.USBDevice{1: drive, 2: keyboard, 3: mouse}, answers: []bool{true, true, false, true, true}}
	r := newRigUSB(t, nil, u)
	for i := 0; i < 2; i++ {
		f, err := r.call(api.MethodUSBCapture, captureParams(drive, 1), nil)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	_, err := r.call(api.MethodUSBCapture, captureParams(keyboard, 2), nil)
	ref := refusal(t, err, "registry_id")
	if !strings.Contains(ref.Reason, "kept") {
		t.Errorf("a no: %v", ref)
	}
	for i := 0; i < 2; i++ {
		f, err := r.call(api.MethodUSBCapture, captureParams(mouse, 3), nil)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.asked) != 5 || len(u.captured) != 4 {
		t.Errorf("%d dialogs, %d captures", len(u.asked), len(u.captured))
	}
	if b, err := os.ReadFile(filepath.Join(r.root, api.USBConsentPath)); err == nil && (strings.Contains(string(b), "0951:1666") || strings.Contains(string(b), "046d:c077")) {
		t.Errorf("a drive's or a mouse's yes was kept: %s", b)
	}
	if len(u.unmounted) != 2 || u.unmounted[0] != 1 {
		t.Errorf("unmounted %v: the drive's volumes, before each capture, and nothing else", u.unmounted)
	}
}

func TestACaptureWhoseCallerGoesTakesNothing(t *testing.T) {
	drive := serialPort
	drive.Vendor, drive.Product, drive.Serial, drive.Class = 0x951, 0x1666, "E0D5", 0
	drive.Interfaces = [][3]uint8{{8, 6, 0x50}}
	u := &fakeUSB{devices: map[uint64]privhelper.USBDevice{1: drive}, wait: true}
	r := newRigUSB(t, nil, u)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := api.Call(ctx, r.sock, api.MethodUSBCapture, captureParams(drive, 1), nil); err == nil {
		t.Fatal("a capture whose caller went returned a stream")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		u.mu.Lock()
		ended := u.askEnded
		u.mu.Unlock()
		if ended != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the dialog still waits after its caller went")
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.unmounted) != 0 || len(u.captured) != 0 {
		t.Errorf("unmounted %v, %d captures", u.unmounted, len(u.captured))
	}
}

func TestADriveInUseIsNotTaken(t *testing.T) {
	drive := serialPort
	drive.Vendor, drive.Product, drive.Serial, drive.Class = 0x951, 0x1666, "E0D5", 0
	drive.Interfaces = [][3]uint8{{8, 6, 0x50}}
	u := &fakeUSB{devices: map[uint64]privhelper.USBDevice{1: drive}, answers: []bool{false, true}, busy: 1}
	r := newRigUSB(t, nil, u)
	if _, err := r.call(api.MethodUSBCapture, captureParams(drive, 1), nil); err == nil {
		t.Fatal("a no was taken")
	}
	u.mu.Lock()
	kept := len(u.unmounted) == 0
	u.mu.Unlock()
	if !kept {
		t.Error("a drive the user kept was unmounted")
	}
	_, err := r.call(api.MethodUSBCapture, captureParams(drive, 1), nil)
	ref := refusal(t, err, "registry_id")
	u.mu.Lock()
	defer u.mu.Unlock()
	if !strings.Contains(ref.Reason, "in use") || len(u.captured) != 0 {
		t.Errorf("a drive in use: %v, %d captures", ref, len(u.captured))
	}
}

func TestACaptureOfAnythingButTheDeviceNamedIsRefused(t *testing.T) {
	hub := serialPort
	hub.Class, hub.Serial = 9, ""
	builtin := serialPort
	builtin.BuiltIn = true
	notUSB := serialPort
	notUSB.HostDevice = false
	u := &fakeUSB{devices: map[uint64]privhelper.USBDevice{1: serialPort, 2: hub, 3: builtin, 4: notUSB}, answers: []bool{true, true, true, true}}
	r := newRigUSB(t, nil, u)
	other := captureParams(serialPort, 1)
	other.Serial = "SOMEONEELSE"
	for name, p := range map[string]api.USBCaptureParams{
		"another serial": other,
		"a hub":          captureParams(hub, 2),
		"built in":       captureParams(builtin, 3),
		"not a device":   captureParams(notUSB, 4),
		"no entry":       captureParams(serialPort, 99),
		"no location":    {RegistryID: 1, Vendor: 0x1209, Product: 1},
	} {
		if _, err := r.call(api.MethodUSBCapture, p, nil); err == nil {
			t.Errorf("%s: captured", name)
		} else {
			refusal(t, err, "")
		}
	}
	u.mu.Lock()
	n, c := len(u.asked), len(u.captured)
	u.mu.Unlock()
	if n != 0 || c != 0 {
		t.Errorf("%d dialogs, %d captures for refused calls", n, c)
	}
	plain := newRig(t, nil)
	_, err := plain.call(api.MethodUSBCapture, captureParams(serialPort, 1), nil)
	var e *api.Error
	if !errors.As(err, &e) || e.Code != api.CodeNotImplemented {
		t.Errorf("a helper with no USB: %v", err)
	}
}
