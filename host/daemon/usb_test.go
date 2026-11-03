package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fev/host/docker/fakeguest"
	"fev/host/usb"
	api "fev/proto/daemon"
	"fev/proto/jsonrpc"
)

func usbDaemon(t *testing.T) (*machinesFixture, *usb.Gadgets, chan api.USBList) {
	t.Helper()
	return usbDaemonWith(t, nil)
}

func usbDaemonWith(t *testing.T, wrap func(*usb.Gadgets) usb.Source) (*machinesFixture, *usb.Gadgets, chan api.USBList) {
	t.Helper()
	disk := filepath.Join(t.TempDir(), "drive.img")
	if err := os.WriteFile(disk, make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	g, err := usb.NewGadgets("acm,storage:" + disk + ":super,pty,fido")
	if err != nil {
		t.Fatal(err)
	}
	var src usb.Source = g
	if wrap != nil {
		src = wrap(g)
	}
	u := &USB{Source: src, Serial: g.SerialPorts, Keys: g.Keys, OpenKey: g.OpenKey, FollowFor: usbTestFollow}
	f := machinesDaemon(t, func(fx *fixture) { fx.opts.Modules = append(fx.opts.Modules, u) }, func(m *Machines) {
		u.Isolated, u.Machine, m.OnState = m.IsIsolated, m.RunState, u.MachineState
	})
	changes := make(chan api.USBList, 64)
	if _, _, err := f.c.Subscribe(bg, api.Events{USB: func(l api.USBList) {
		select {
		case changes <- l:
		default:
		}
	}}); err != nil {
		t.Fatal(err)
	}
	return f, g, changes
}

const usbTestFollow = 500 * time.Millisecond

func waitUSB(t *testing.T, changes chan api.USBList, what string, until func(api.USBList) bool) api.USBList {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case l := <-changes:
			if until(l) {
				return l
			}
		case <-deadline:
			t.Fatalf("no usb.changed with %s", what)
		}
	}
}

func device(l api.USBList, id string) (api.USBDevice, bool) {
	for _, d := range l.Devices {
		if d.ID == id {
			return d, true
		}
	}
	return api.USBDevice{}, false
}

func TestADeviceIsAttachedThroughTheRelayAndDetachedByItsPort(t *testing.T) {
	f, _, changes := usbDaemon(t)
	l, err := f.c.USBList(bg)
	if err != nil || len(l.Devices) != 3 || len(l.Ports) != 0 {
		t.Fatalf("usb.list with the VM stopped: %+v %v", l, err)
	}
	if err := api.CheckUSBList(*l); err != nil {
		t.Error(err)
	}
	acm := l.Devices[0]
	if acm.ID != "14100000" || acm.Vendor != 0x1209 || acm.ProductName != "fev test serial" || acm.State != api.USBNotShared || len(acm.Interfaces) != 2 {
		t.Errorf("the serial gadget: %+v", acm)
	}
	d, err := f.c.USBAttach(bg, api.USBAttachParams{ID: "14100000"})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	if d.State != api.USBAttached || d.Port != 1 || d.BusID != "3-1" || strings.Join(d.Nodes, ",") != "bus/usb/003/002,ttyACM0" || len(d.Drivers) == 0 {
		t.Errorf("attached: %+v", d)
	}
	waitUSB(t, changes, "14100000 attached on port 1", func(l api.USBList) bool {
		d, ok := device(l, "14100000")
		return ok && d.State == api.USBAttached && len(l.Ports) == 1 && l.Ports[0].Port == 1
	})
	info, err := f.c.USBInfo(bg, "1209:0001")
	if err != nil || info.State != api.USBAttached || info.Port != 1 {
		t.Errorf("info by vendor and product: %+v %v", info, err)
	}
	if _, err := f.c.USBAttach(bg, api.USBAttachParams{ID: "14100000"}); err == nil || !strings.Contains(err.Error(), "already attached") {
		t.Errorf("a second attach: %v", err)
	}
	if err := f.c.USBDetach(bg, api.USBDetachParams{ID: "1"}); err != nil {
		t.Fatalf("detach port 1: %v", err)
	}
	l = ptr(waitUSB(t, changes, "14100000 given back", func(l api.USBList) bool {
		d, ok := device(l, "14100000")
		return ok && d.State == api.USBNotShared && len(l.Ports) == 0
	}))
	if d, err := f.c.USBAttach(bg, api.USBAttachParams{ID: "14100000"}); err != nil || d.Port != 1 {
		t.Errorf("attached again: %+v %v", d, err)
	}
	d, err = f.c.USBAttach(bg, api.USBAttachParams{ID: "14200000"})
	if err != nil || d.Port != 16 || !strings.Contains(strings.Join(d.Nodes, ","), "sda") {
		t.Errorf("the drive: %+v %v", d, err)
	}
	if err := f.c.USBDetach(bg, api.USBDetachParams{ID: "14200000"}); err != nil {
		t.Error(err)
	}
}

func ptr[T any](v T) *T { return &v }

func TestADevicePulledOutWhileAttachedLeavesTheGuest(t *testing.T) {
	f, g, changes := usbDaemon(t)
	if _, err := f.c.USBAttach(bg, api.USBAttachParams{ID: "14100000"}); err != nil {
		t.Fatal(err)
	}
	if err := g.Unplug("14100000"); err != nil {
		t.Fatal(err)
	}
	waitUSB(t, changes, "14100000 gone and its port free", func(l api.USBList) bool {
		_, ok := device(l, "14100000")
		return !ok && len(l.Ports) == 0
	})
	time.Sleep(usbTestFollow + 200*time.Millisecond)
	if err := g.Plug("14100000"); err != nil {
		t.Fatal(err)
	}
	waitUSB(t, changes, "14100000 back", func(l api.USBList) bool {
		d, ok := device(l, "14100000")
		return ok && d.State == api.USBNotShared
	})
	time.Sleep(200 * time.Millisecond)
	if l, _ := f.c.USBList(bg); len(l.Ports) != 0 {
		t.Errorf("a device plugged back after the window was attached: %+v", l.Ports)
	}
	if _, err := f.c.USBAttach(bg, api.USBAttachParams{ID: "14100000"}); err != nil {
		t.Fatal(err)
	}
	g.Unplug("14100000")
	waitUSB(t, changes, "14100000 gone", func(l api.USBList) bool { _, ok := device(l, "14100000"); return !ok })
	g.Plug("14100000")
	waitUSB(t, changes, "14100000 attached again within the window", func(l api.USBList) bool {
		d, ok := device(l, "14100000")
		return ok && d.State == api.USBAttached
	})
}

func TestADeviceThatReenumeratesStaysLinuxs(t *testing.T) {
	f, g, changes := usbDaemon(t)
	op, err := f.c.CreateMachine(bg, api.MachinesCreateParams{Name: "dev", Distro: "ubuntu"})
	if err != nil {
		t.Fatal(err)
	}
	if end := f.ended(op.ID); end.State != api.OperationDone {
		t.Fatalf("the machine's create: %+v", end)
	}
	if _, err := f.c.USBAttach(bg, api.USBAttachParams{ID: "14100000", Machine: "dev"}); err != nil {
		t.Fatal(err)
	}
	if err := g.Reenumerate("14100000"); err != nil {
		t.Fatal(err)
	}
	l := waitUSB(t, changes, "the bootloader attached to dev", func(l api.USBList) bool {
		d, ok := device(l, "14100000")
		return ok && d.Product == 0x8001 && d.State == api.USBAttached
	})
	if d, _ := device(l, "14100000"); d.Machine != "dev" || !strings.Contains(d.ProductName, "bootloader") {
		t.Errorf("after the re-enumeration: %+v", d)
	}
	g.Reenumerate("14100000")
	waitUSB(t, changes, "the device attached again", func(l api.USBList) bool {
		d, ok := device(l, "14100000")
		return ok && d.Product == 0x0001 && d.State == api.USBAttached && d.Machine == "dev"
	})
}

func TestADetachDuringAnAttachEndsIt(t *testing.T) {
	opened := make(chan struct{}, 1)
	f, _, changes := usbDaemonWith(t, func(g *usb.Gadgets) usb.Source { return &askingSource{Gadgets: g, asked: opened} })
	attached := make(chan error, 1)
	go func() {
		_, err := f.c.USBAttach(bg, api.USBAttachParams{ID: "14100000"})
		attached <- err
	}()
	<-opened
	waitUSB(t, changes, "14100000 attaching", func(l api.USBList) bool {
		d, ok := device(l, "14100000")
		return ok && d.State == api.USBAttaching
	})
	if _, err := f.c.USBAttach(bg, api.USBAttachParams{ID: "14100000"}); err == nil || !strings.Contains(err.Error(), "being attached") {
		t.Errorf("a second attach while the first waits: %v", err)
	}
	start := time.Now()
	if err := f.c.USBDetach(bg, api.USBDetachParams{ID: "14100000"}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the detach took %v", d)
	}
	if err := <-attached; err == nil || !strings.Contains(err.Error(), "detached before it was attached") {
		t.Errorf("the attach: %v", err)
	}
	l, _ := f.c.USBList(bg)
	if d, _ := device(*l, "14100000"); d.State != api.USBNotShared || d.Error != "" {
		t.Errorf("after: %+v", d)
	}
}

type askingSource struct {
	*usb.Gadgets
	asked chan struct{}
}

func (s *askingSource) Open(ctx context.Context, d usb.Device) (net.Conn, error) {
	s.asked <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestAttachesThatCannotBeAreRefusedInOneLine(t *testing.T) {
	f, _, _ := usbDaemon(t)
	op, err := f.c.CreateMachine(bg, api.MachinesCreateParams{Name: "iso", Distro: "ubuntu", Isolated: true})
	if err != nil {
		t.Fatal(err)
	}
	if end := f.ended(op.ID); end.State != api.OperationDone {
		t.Fatalf("the isolated machine's create: %+v", end)
	}
	for _, c := range []struct {
		p    api.USBAttachParams
		want string
	}{
		{api.USBAttachParams{ID: "14100000", Machine: "iso"}, "isolated"},
		{api.USBAttachParams{ID: "9-9"}, "not attachable"},
		{api.USBAttachParams{ID: "9-9", Machine: "nosuch"}, `no machine "nosuch"`},
	} {
		_, err := f.c.USBAttach(bg, c.p)
		var e *jsonrpc.Error
		if !errors.As(err, &e) || !strings.Contains(err.Error(), c.want) || strings.Contains(e.Message, "\n") {
			t.Errorf("%+v: %v, want %q", c.p, err, c.want)
		}
	}
	l, _ := f.c.USBList(bg)
	if d, _ := device(*l, "14100000"); d.State != api.USBNotShared {
		t.Errorf("a refused attach left %+v", d)
	}
	if err := f.c.USBDetach(bg, api.USBDetachParams{ID: "14100000"}); err == nil || !strings.Contains(err.Error(), "not attached") {
		t.Errorf("detach of a device not attached: %v", err)
	}
	if err := f.c.USBDetach(bg, api.USBDetachParams{ID: "99"}); err == nil {
		t.Error("port 99 was detached")
	}
	if err := f.c.USBDetach(bg, api.USBDetachParams{ID: "3"}); err != nil {
		t.Errorf("a free port: %v", err)
	}
}

func TestARememberedDeviceIsAttachedAgainWhenPluggedIn(t *testing.T) {
	f, g, changes := usbDaemon(t)
	d, err := f.c.USBAttach(bg, api.USBAttachParams{ID: "14100000", Remember: true})
	if err != nil || !d.Remembered {
		t.Fatalf("attach --remember: %+v %v", d, err)
	}
	v, _ := f.c.ConfigGet(bg, api.KeyUSBRemembered)
	if got := v[api.KeyUSBRemembered].Value; strings.TrimSpace(strings.Join(anyStrings(got), " ")) != "1209:0001:FEVACM0001" {
		t.Errorf("usb.remembered is %v", got)
	}
	g.Unplug("14100000")
	waitUSB(t, changes, "14100000 gone", func(l api.USBList) bool { _, ok := device(l, "14100000"); return !ok })
	g.Plug("14100000")
	waitUSB(t, changes, "14100000 attached again", func(l api.USBList) bool {
		d, ok := device(l, "14100000")
		return ok && d.State == api.USBAttached && d.Remembered
	})
	if err := f.c.USBDetach(bg, api.USBDetachParams{ID: "14100000"}); err != nil {
		t.Fatal(err)
	}
	waitUSB(t, changes, "14100000 given back", func(l api.USBList) bool {
		d, ok := device(l, "14100000")
		return ok && d.State == api.USBNotShared
	})
	g.Unplug("14200000")
	g.Plug("14200000")
	time.Sleep(300 * time.Millisecond)
	if l, _ := f.c.USBList(bg); len(l.Ports) != 0 {
		t.Errorf("a remembered device given back by hand was attached again: %+v", l.Ports)
	}
	g.Unplug("14100000")
	time.Sleep(usbTestFollow)
	g.Plug("14100000")
	waitUSB(t, changes, "14100000 attached again once replugged", func(l api.USBList) bool {
		d, ok := device(l, "14100000")
		return ok && d.State == api.USBAttached
	})
	if err := f.c.USBDetach(bg, api.USBDetachParams{ID: "14100000", Forget: true}); err != nil {
		t.Fatal(err)
	}
	g.Unplug("14100000")
	time.Sleep(usbTestFollow)
	g.Plug("14100000")
	waitUSB(t, changes, "14100000 back, not shared", func(l api.USBList) bool {
		d, ok := device(l, "14100000")
		return ok && d.State == api.USBNotShared && !d.Remembered
	})
	time.Sleep(300 * time.Millisecond)
	if l, _ := f.c.USBList(bg); len(l.Ports) != 0 {
		t.Errorf("a forgotten device was attached: %+v", l.Ports)
	}
}

func TestARememberedDeviceGoesToItsMachineWhenItStarts(t *testing.T) {
	f, _, changes := usbDaemon(t)
	op, err := f.c.CreateMachine(bg, api.MachinesCreateParams{Name: "dev", Distro: "ubuntu"})
	if err != nil {
		t.Fatal(err)
	}
	if end := f.ended(op.ID); end.State != api.OperationDone {
		t.Fatalf("the machine's create: %+v", end)
	}
	if _, err := f.c.USBAttach(bg, api.USBAttachParams{ID: "14100000", Machine: "dev", Remember: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.StopMachine(bg, api.MachinesStopParams{Name: "dev"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.VMStop(bg, api.StopParams{}); err != nil {
		t.Fatal(err)
	}
	waitUSB(t, changes, "14100000 given back at the stop", func(l api.USBList) bool {
		d, ok := device(l, "14100000")
		return ok && d.State == api.USBNotShared
	})
	if _, err := f.c.VMStart(bg, api.StartParams{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	l, _ := f.c.USBList(bg)
	if d, _ := device(*l, "14100000"); d.State != api.USBNotShared || d.Error != "" {
		t.Errorf("with its machine stopped: %+v", d)
	}
	if _, err := f.c.StartMachine(bg, "dev"); err != nil {
		t.Fatal(err)
	}
	waitUSB(t, changes, "14100000 attached to dev at its start", func(l api.USBList) bool {
		d, ok := device(l, "14100000")
		return ok && d.State == api.USBAttached && d.Machine == "dev"
	})
}

func anyStrings(v any) []string {
	var out []string
	if l, ok := v.([]any); ok {
		for _, x := range l {
			out = append(out, fmt.Sprint(x))
		}
	}
	return out
}

func TestTheVMsStopGivesAttachedDevicesBack(t *testing.T) {
	f, _, changes := usbDaemon(t)
	if _, err := f.c.USBAttach(bg, api.USBAttachParams{ID: "14200000"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.VMStop(bg, api.StopParams{}); err != nil {
		t.Fatal(err)
	}
	waitUSB(t, changes, "14200000 given back at the stop", func(l api.USBList) bool {
		d, ok := device(l, "14200000")
		return ok && d.State == api.USBNotShared && len(l.Ports) == 0
	})
}

func TestTheMacsSerialPortsAreForwardedAndRelayed(t *testing.T) {
	f, _, _ := usbDaemon(t)
	if _, err := f.c.VMStart(bg, api.StartParams{}); err != nil {
		t.Fatal(err)
	}
	f.running()
	open := func(port string) (string, error) {
		var back []byte
		var err error
		for i := 0; i < 50; i++ {
			back, err = f.hostStream("serial:"+port, "ping")
			if err == nil || strings.Contains(err.Error(), "no serial port") {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		return string(back), err
	}
	for i := 0; i < 3; i++ {
		if back, err := open("cu.fevtest"); err != nil || back != "ping" {
			t.Fatalf("open %d: the port gave back %q: %v", i+1, back, err)
		}
	}
	if _, err := open("cu.nosuch"); err == nil || !strings.Contains(err.Error(), "no serial port") {
		t.Errorf("a port the Mac lacks: %v", err)
	}
	l, err := f.c.SerialList(bg)
	if err != nil || len(l.Devices) != 2 || l.Devices[0].Name != "cu.fevtest" {
		t.Errorf("serial.list: %+v %v", l, err)
	}
	if _, err := f.c.ConfigSet(bg, map[string]any{api.KeySerialForward: false}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.hostStream("serial:tty.fevtest", "ping"); err == nil {
		t.Error("a port was opened with serial.forward off")
	}
}

func TestTheMacsKeysAreForwardedAndRelayed(t *testing.T) {
	f, g, _ := usbDaemon(t)
	if _, err := f.c.VMStart(bg, api.StartParams{}); err != nil {
		t.Fatal(err)
	}
	f.running()
	init := func() (string, error) {
		var back []byte
		var err error
		for i := 0; i < 50; i++ {
			back, err = f.hostStream("key:14300000", "nonce-01")
			if err == nil || strings.Contains(err.Error(), "no security key") {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		return string(back), err
	}
	for i := 0; i < 2; i++ {
		if back, err := init(); err != nil || !strings.HasPrefix(back, "nonce-01") {
			t.Fatalf("open %d: the key answered %q: %v", i+1, back, err)
		}
	}
	l, err := f.c.USBList(bg)
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := device(*l, "14300000"); d.State != api.USBForwarded || !d.FIDO {
		t.Errorf("the key's device: %+v", d)
	}
	if _, err := f.c.USBAttach(bg, api.USBAttachParams{ID: "14300000"}); err == nil || !strings.Contains(err.Error(), "forwarded") {
		t.Errorf("an attach of a forwarded key with no confirmation: %v", err)
	}
	if _, err := f.c.ConfigSet(bg, map[string]any{api.KeyKeysForward: false}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.hostStream("key:14300000", "nonce-02"); err == nil {
		t.Error("a key was opened with keys.forward off")
	}
	if l, _ := f.c.USBList(bg); l != nil {
		if d, _ := device(*l, "14300000"); d.State != api.USBNotShared {
			t.Errorf("with keys.forward off the key's device is %s", d.State)
		}
	}
	f.c.ConfigSet(bg, map[string]any{api.KeyKeysForward: true})
	if back, err := init(); err != nil || !strings.HasPrefix(back, "nonce-01") {
		t.Fatalf("keys.forward on again: %q %v", back, err)
	}
	g.Unplug("14300000")
	if _, err := f.hostStream("key:14300000", "nonce-03"); err == nil {
		t.Error("an unplugged key was opened")
	}
}

func (f *machinesFixture) hostStream(service, payload string) ([]byte, error) {
	sock := filepath.Join(f.layout.VMDir(), fmt.Sprintf("vsock_%d.sock", fakeguest.PortEngine))
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	defer c.CloseIdleConnections()
	resp, err := c.Post("http://docker/_fake/host-stream/"+service, "application/octet-stream", strings.NewReader(payload))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%d %s", resp.StatusCode, b)
	}
	return b, nil
}
