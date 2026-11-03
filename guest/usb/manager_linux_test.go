package usb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"fev/guest/internal/cuse"
	api "fev/proto/agent"
)

type fakeSys struct {
	t     *testing.T
	root  string
	mu    sync.Mutex
	lines map[int]string
}

func newFakeSys(t *testing.T) *fakeSys {
	f := &fakeSys{t: t, root: t.TempDir(), lines: map[int]string{}}
	for _, p := range []int{0, 1, 15, 16} {
		f.lines[p] = freeLine(p)
	}
	os.MkdirAll(filepath.Join(f.root, "devices/platform/vhci_hcd.0"), 0o755)
	os.MkdirAll(filepath.Join(f.root, "bus/usb/devices"), 0o755)
	f.write()
	return f
}

func freeLine(p int) string {
	hub := "hs"
	if p >= 15 {
		hub = "ss"
	}
	return hub + "  " + pad(p) + " 004 000 00000000 000000 0-0"
}

func pad(p int) string { return fmt.Sprintf("%04d", p) }

func (f *fakeSys) write() {
	f.mu.Lock()
	defer f.mu.Unlock()
	text := "hub port sta spd dev      sockfd local_busid\n"
	for _, p := range []int{0, 1, 15, 16} {
		text += f.lines[p] + "\n"
	}
	if err := os.WriteFile(filepath.Join(f.root, "devices/platform/vhci_hcd.0/status"), []byte(text), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeSys) enumerate(p int, busid, driver string) {
	dev := filepath.Join(f.root, "devices/platform/vhci_hcd.0/usb3", busid)
	files := map[string]string{
		"busnum": "3\n", "devnum": "2\n",
		"uevent":                          "MAJOR=189\nMINOR=257\nDEVNAME=bus/usb/003/002\n",
		busid + ":1.0/tty/ttyACM0/uevent": "MAJOR=166\nMINOR=0\nDEVNAME=ttyACM0\n",
	}
	for rel, content := range files {
		os.MkdirAll(filepath.Dir(filepath.Join(dev, rel)), 0o755)
		os.WriteFile(filepath.Join(dev, rel), []byte(content), 0o644)
	}
	drv := filepath.Join(f.root, "bus/usb/drivers", driver)
	os.MkdirAll(drv, 0o755)
	os.Symlink(filepath.Join(f.root, "bus/usb/drivers/usb"), filepath.Join(dev, "driver"))
	os.Symlink(drv, filepath.Join(dev, busid+":1.0", "driver"))
	os.Symlink(dev, filepath.Join(f.root, "bus/usb/devices", busid))
	f.mu.Lock()
	f.lines[p] = "hs  " + pad(p) + " 006 003 00010002 000004 " + busid
	f.mu.Unlock()
	f.write()
}

func (f *fakeSys) handed(p int) {
	f.mu.Lock()
	f.lines[p] = "hs  " + pad(p) + " 005 003 00010002 000004 0-0"
	if p >= 15 {
		f.lines[p] = "ss  " + pad(p) + " 005 005 00010002 000004 0-0"
	}
	f.mu.Unlock()
	f.write()
}

func (f *fakeSys) unplug(p int) {
	f.mu.Lock()
	f.lines[p] = freeLine(p)
	f.mu.Unlock()
	f.write()
}

func (f *fakeSys) attachWritten() string {
	b, _ := os.ReadFile(filepath.Join(f.root, "devices/platform/vhci_hcd.0/attach"))
	return string(b)
}

func stream(t *testing.T) net.Conn {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	syscall.Close(fds[1])
	c, err := net.FileConn(os.NewFile(uintptr(fds[0]), "stream"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func newTestManager(f *fakeSys, machines []Machine, lists chan<- api.USBList) *Manager {
	return NewManager(Options{
		Sys:       f.root,
		Machines:  func() []Machine { return machines },
		Notify:    func(l api.USBList) { lists <- l },
		Enumerate: 2 * time.Second,
	})
}

func TestAnAttachedDeviceIsListedWithItsNodesUntilItsPortIsFree(t *testing.T) {
	f := newFakeSys(t)
	lists := make(chan api.USBList, 32)
	m := newTestManager(f, nil, lists)
	r, err := m.Reserve(api.USBAttachParams{ID: "1-2", Speed: api.USBSpeedHigh, Vendor: 0x1209, Product: 1})
	if err != nil {
		t.Fatal(err)
	}
	if l := <-lists; len(l.Ports) != 1 || l.Ports[0].Port != 1 || l.Ports[0].State != api.USBAttaching {
		t.Fatalf("after the reservation: %+v", l)
	}
	r2, err := m.Reserve(api.USBAttachParams{ID: "1-3", Speed: api.USBSpeedFull})
	if err != nil {
		t.Fatal(err)
	}
	<-lists
	if l := m.List(); len(l.Ports) != 2 || l.Ports[1].Port != 2 {
		t.Fatalf("two reservations: %+v", l)
	}
	r2.Release()
	<-lists
	f.handed(0)
	go func() {
		for i := 0; i < 100 && f.attachWritten() == ""; i++ {
			time.Sleep(10 * time.Millisecond)
		}
		f.enumerate(0, "3-1", "cdc_acm")
	}()
	port, err := r.Attach(context.Background(), stream(t), 0x10002)
	if err != nil {
		t.Fatal(err)
	}
	if w := strings.Fields(f.attachWritten()); len(w) != 4 || w[0] != "0" || w[2] != "65538" || w[3] != "3" {
		t.Errorf("attach written %q", f.attachWritten())
	}
	if port.State != api.USBAttached || port.BusID != "3-1" || port.Bus != 3 || port.Dev != 2 ||
		strings.Join(port.Drivers, ",") != "cdc_acm" || strings.Join(port.Nodes, ",") != "bus/usb/003/002,ttyACM0" {
		t.Errorf("attached %+v", port)
	}
	f.unplug(0)
	m.rescan()
	if l := m.List(); len(l.Ports) != 0 {
		t.Errorf("after the unplug: %+v", l)
	}
	saw := false
	for len(lists) > 0 {
		if l := <-lists; len(l.Ports) == 0 {
			saw = true
		}
	}
	if !saw {
		t.Error("no change said the device left")
	}
}

func TestAnAttachThatDoesNotEnumerateGivesItsPortBack(t *testing.T) {
	f := newFakeSys(t)
	lists := make(chan api.USBList, 32)
	m := newTestManager(f, nil, lists)
	m.o.Enumerate = 200 * time.Millisecond
	r, err := m.Reserve(api.USBAttachParams{ID: "2-1", Speed: api.USBSpeedSuper})
	if err != nil {
		t.Fatal(err)
	}
	f.handed(15)
	if _, err := r.Attach(context.Background(), stream(t), 1); err == nil || !strings.Contains(err.Error(), "did not enumerate") {
		t.Errorf("attach: %v", err)
	}
	if l := m.List(); len(l.Ports) != 0 {
		t.Errorf("the port was kept: %+v", l)
	}
	f.unplug(15)
	r, _ = m.Reserve(api.USBAttachParams{ID: "2-1", Speed: api.USBSpeedSuper})
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if _, err := r.Attach(context.Background(), a, 1); err == nil {
		t.Error("a pipe was taken as a socket")
	}
	m.Reserve(api.USBAttachParams{ID: "2-2", Speed: api.USBSpeedSuper})
	m.Reserve(api.USBAttachParams{ID: "2-3", Speed: api.USBSpeedSuper})
	if _, err := m.Reserve(api.USBAttachParams{ID: "2-4", Speed: api.USBSpeedSuper}); err == nil || !strings.Contains(err.Error(), "SuperSpeed") {
		t.Errorf("a third SuperSpeed device: %v", err)
	}
}

func TestAnAttachForAnIsolatedOrStoppedMachineIsRefused(t *testing.T) {
	f := newFakeSys(t)
	lists := make(chan api.USBList, 32)
	m := newTestManager(f, []Machine{{Name: "u24", PID: 1}, {Name: "iso", PID: 2, Isolated: true}}, lists)
	if _, err := m.Reserve(api.USBAttachParams{ID: "1-2", Speed: api.USBSpeedHigh, Machine: "iso"}); !errors.Is(err, ErrIsolated) {
		t.Errorf("isolated: %v", err)
	}
	if _, err := m.Reserve(api.USBAttachParams{ID: "1-2", Speed: api.USBSpeedHigh, Machine: "f43"}); !errors.Is(err, ErrNoMachine) {
		t.Errorf("stopped: %v", err)
	}
	if len(m.List().Ports) != 0 {
		t.Error("a port was taken")
	}
	if _, err := m.Reserve(api.USBAttachParams{ID: "1-2", Speed: api.USBSpeedHigh, Machine: "u24"}); err != nil {
		t.Errorf("a running machine: %v", err)
	}
}

func TestTheForwardedPortsAreExactlyTheList(t *testing.T) {
	f := newFakeSys(t)
	dev := t.TempDir()
	var mu sync.Mutex
	serving := map[string]bool{}
	m := NewManager(Options{
		Sys: f.root, Dev: dev, Machines: func() []Machine { return nil },
		SerialDial: func(string) func(context.Context) (net.Conn, error) {
			return func(context.Context) (net.Conn, error) { return nil, errors.New("no host") }
		},
		ServeCUSE: func(ctx context.Context, name string, _ cuse.Device) error {
			os.WriteFile(filepath.Join(dev, name), nil, 0o600)
			mu.Lock()
			serving[name] = true
			mu.Unlock()
			<-ctx.Done()
			mu.Lock()
			delete(serving, name)
			mu.Unlock()
			return nil
		},
	})
	got, err := m.SetSerial([]string{"cu.usbserial-A5", "tty.usbserial-A5"})
	if err != nil || strings.Join(got, ",") != "cu.usbserial-A5,tty.usbserial-A5" {
		t.Fatalf("set: %v %v", got, err)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(filepath.Join(dev, "cu.usbserial-A5"), &st); err != nil || st.Mode&0o777 != 0o660 || st.Gid != dialoutGID {
		t.Errorf("the node: mode %o gid %d %v", st.Mode&0o777, st.Gid, err)
	}
	got, err = m.SetSerial([]string{"tty.usbserial-A5"})
	if err != nil || strings.Join(got, ",") != "tty.usbserial-A5" {
		t.Fatalf("set again: %v %v", got, err)
	}
	mu.Lock()
	if serving["cu.usbserial-A5"] || !serving["tty.usbserial-A5"] {
		t.Errorf("serving %v", serving)
	}
	mu.Unlock()
	if _, err := m.SetSerial([]string{"../ttyS0"}); err == nil {
		t.Error("a path was taken as a port")
	}
	if got := m.SerialPorts(); strings.Join(got, ",") != "tty.usbserial-A5" {
		t.Errorf("a refused set changed the ports: %v", got)
	}
	m.SetSerial(nil)
}

type fakeUhid struct {
	f      *fakeSys
	dev    string
	n      int
	phys   string
	closed chan struct{}
	once   sync.Once
}

func (u *fakeUhid) Read([]byte) (int, error) {
	<-u.closed
	return 0, errors.New("closed")
}

func (u *fakeUhid) Write(p []byte) (int, error) {
	dir := filepath.Join(u.f.root, "bus/hid/devices", fmt.Sprintf("0003:1050:0407.%04d", u.n))
	switch p[0] {
	case 11:
		u.phys = strings.TrimRight(string(p[4+128:4+192]), "\x00")
		os.MkdirAll(filepath.Join(dir, "hidraw", fmt.Sprintf("hidraw%d", u.n)), 0o755)
		os.WriteFile(filepath.Join(dir, "uevent"), []byte("HID_ID=0003:00001050:00000407\nHID_PHYS="+u.phys+"\n"), 0o644)
		os.WriteFile(filepath.Join(dir, "hidraw", fmt.Sprintf("hidraw%d", u.n), "dev"), []byte(fmt.Sprintf("241:%d\n", u.n)), 0o644)
		os.WriteFile(filepath.Join(u.dev, fmt.Sprintf("hidraw%d", u.n)), nil, 0o600)
	case 1:
		os.RemoveAll(dir)
		os.Remove(filepath.Join(u.dev, fmt.Sprintf("hidraw%d", u.n)))
	}
	return len(p), nil
}

func (u *fakeUhid) Close() error { u.once.Do(func() { close(u.closed) }); return nil }

func TestTheForwardedKeysAreExactlyTheList(t *testing.T) {
	f := newFakeSys(t)
	dev := t.TempDir()
	var mu sync.Mutex
	made := 0
	m := NewManager(Options{
		Sys: f.root, Dev: dev, Machines: func() []Machine { return nil },
		KeyDial: func(string) func(context.Context) (io.ReadWriteCloser, error) {
			return func(context.Context) (io.ReadWriteCloser, error) { return nil, errors.New("no host") }
		},
		Uhid: func() (io.ReadWriteCloser, error) {
			mu.Lock()
			defer mu.Unlock()
			made++
			return &fakeUhid{f: f, dev: dev, n: made - 1, closed: make(chan struct{})}, nil
		},
	})
	key := api.KeyInfo{ID: "1-2", Name: "YubiKey", Vendor: 0x1050, Product: 0x0407, Descriptor: []byte{6, 0xd0, 0xf1}}
	got, err := m.SetKeys([]api.KeyInfo{key})
	if err != nil || len(got) != 1 || got[0] != (api.KeyNode{ID: "1-2", Node: "hidraw0"}) {
		t.Fatalf("set: %+v %v", got, err)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(filepath.Join(dev, "hidraw0"), &st); err != nil || st.Mode&0o777 != 0o666 {
		t.Errorf("the node: mode %o %v", st.Mode&0o777, err)
	}
	if got, _ := m.SetKeys([]api.KeyInfo{key}); made != 1 || got[0].Node != "hidraw0" {
		t.Errorf("the same list made another device: %d %+v", made, got)
	}
	key.Descriptor = []byte{6, 0xd0, 0xf1, 9, 1}
	got, err = m.SetKeys([]api.KeyInfo{key})
	if err != nil || made != 2 || len(got) != 1 || got[0].Node != "hidraw1" {
		t.Fatalf("another descriptor: %d %+v %v", made, got, err)
	}
	if _, err := os.Stat(filepath.Join(dev, "hidraw0")); err == nil {
		t.Error("the old device's node is still there")
	}
	if _, err := m.SetKeys([]api.KeyInfo{{ID: "../x", Descriptor: []byte{1}}}); err == nil {
		t.Error("a bad ID was taken")
	}
	if got := m.Keys(); len(got) != 1 {
		t.Errorf("a refused set changed the keys: %+v", got)
	}
	if got, err := m.SetKeys(nil); err != nil || len(got) != 0 {
		t.Errorf("none: %+v %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dev, "hidraw1")); err == nil {
		t.Error("a dropped key's node is still there")
	}
}

func TestAnAdaptersInterfaceMovesIntoItsMachine(t *testing.T) {
	f := newFakeSys(t)
	lists := make(chan api.USBList, 64)
	var mu sync.Mutex
	moves := map[string]int{}
	m := NewManager(Options{
		Sys:       f.root,
		Machines:  func() []Machine { return []Machine{{Name: "u24", PID: 4242}} },
		Notify:    func(l api.USBList) { lists <- l },
		Enumerate: 2 * time.Second,
		MoveNetdev: func(name string, pid int) error {
			mu.Lock()
			moves[name] = pid
			mu.Unlock()
			return os.RemoveAll(filepath.Join(f.root, "devices/platform/vhci_hcd.0/usb3/3-1/3-1:1.0/net", name))
		},
	})
	for i, machine := range []string{"u24", ""} {
		r, err := m.Reserve(api.USBAttachParams{ID: fmt.Sprintf("1-%d", i+2), Speed: api.USBSpeedHigh, Machine: machine})
		if err != nil {
			t.Fatal(err)
		}
		busid := fmt.Sprintf("3-%d", i+1)
		f.handed(i)
		go func() {
			for j := 0; j < 100 && f.attachWritten() == ""; j++ {
				time.Sleep(10 * time.Millisecond)
			}
			f.enumerate(i, busid, "cdc_ether")
			os.MkdirAll(filepath.Join(f.root, "devices/platform/vhci_hcd.0/usb3", busid, busid+":1.0/net", fmt.Sprintf("eth%d", i+1)), 0o755)
		}()
		if _, err := r.Attach(context.Background(), stream(t), 0x10002); err != nil {
			t.Fatal(err)
		}
		os.Remove(filepath.Join(f.root, "devices/platform/vhci_hcd.0/attach"))
	}
	for i := 0; i < 50; i++ {
		m.rescan()
		mu.Lock()
		n := len(moves)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	m.rescan()
	mu.Lock()
	if len(moves) != 1 || moves["eth1"] != 4242 {
		t.Errorf("moved %v", moves)
	}
	mu.Unlock()
	l := m.List()
	if len(l.Ports) != 2 || strings.Join(l.Ports[0].Netdevs, ",") != "eth1" || strings.Join(l.Ports[1].Netdevs, ",") != "eth2" {
		t.Errorf("listed %+v", l.Ports)
	}
}

type fakeDeny struct {
	mu     sync.Mutex
	nodes  []Node
	closed bool
}

func (d *fakeDeny) Set(nodes []Node) error {
	d.mu.Lock()
	d.nodes = append([]Node{}, nodes...)
	d.mu.Unlock()
	return nil
}

func (d *fakeDeny) Close() error { d.closed = true; return nil }

func (d *fakeDeny) get() []Node {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.nodes
}

func TestADeviceGivenToOneMachineIsRefusedInTheOthers(t *testing.T) {
	f := newFakeSys(t)
	lists := make(chan api.USBList, 64)
	var mu sync.Mutex
	made := map[string]*fakeDeny{}
	machines := []Machine{{Name: "u24", Group: "/g/u24", PID: 4242}, {Name: "u26", Group: "/g/u26", PID: 4343}, {Name: "iso", Group: "/g/iso", PID: 4444, Isolated: true}}
	m := NewManager(Options{
		Sys: f.root, Machines: func() []Machine { return machines }, Notify: func(l api.USBList) { lists <- l }, Enumerate: 2 * time.Second,
		DenyList: func(group string) (DenyList, error) {
			mu.Lock()
			defer mu.Unlock()
			d := &fakeDeny{}
			made[group] = d
			return d, nil
		},
	})
	m.Mirror()
	if len(made) != 0 {
		t.Fatalf("lists made with no device: %v", made)
	}
	r, err := m.Reserve(api.USBAttachParams{ID: "1-2", Speed: api.USBSpeedHigh, Machine: "u24"})
	if err != nil {
		t.Fatal(err)
	}
	f.handed(0)
	go func() {
		for j := 0; j < 100 && f.attachWritten() == ""; j++ {
			time.Sleep(10 * time.Millisecond)
		}
		f.enumerate(0, "3-1", "cdc_acm")
	}()
	if _, err := r.Attach(context.Background(), stream(t), 0x10002); err != nil {
		t.Fatal(err)
	}
	m.Mirror()
	mu.Lock()
	defer mu.Unlock()
	if _, ok := made["/g/u24"]; ok {
		t.Error("the machine given the device has a list")
	}
	if _, ok := made["/g/iso"]; ok {
		t.Error("the isolated machine has a list")
	}
	d := made["/g/u26"]
	if d == nil {
		t.Fatal("u26 has no list")
	}
	if n := d.get(); len(n) != 2 || n[0].Major != 189 || n[1].Name != "ttyACM0" {
		t.Fatalf("u26's list: %+v", n)
	}
	mu.Unlock()
	f.unplug(0)
	m.rescan()
	m.Mirror()
	mu.Lock()
	if n := d.get(); len(n) != 0 {
		t.Errorf("the device left, its nodes are still refused: %+v", n)
	}
}
