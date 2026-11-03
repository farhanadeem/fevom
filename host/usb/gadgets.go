package usb

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"fev/host/usb/fido"
	"fev/host/usb/gadget"
	"fev/proto/usbip"
)

type Gadgets struct {
	mu      sync.Mutex
	devs    []*gadgetDev
	watches map[int]func()
	next    int
	pty     string
}

type gadgetDev struct {
	Device
	kind, file string
	unplugged  bool
	open       map[net.Conn]bool
	key        *fido.SoftKey
	keys       map[*gadgetKey]bool
	ar9271     *gadget.AR9271
}

const GadgetBus = 20

func NewGadgets(spec string) (*Gadgets, error) {
	g := &Gadgets{watches: map[int]func(){}}
	n := 0
	for _, item := range strings.Split(spec, ",") {
		parts := strings.Split(strings.TrimSpace(item), ":")
		if parts[0] == "pty" {
			if g.pty != "" {
				return nil, fmt.Errorf("usb gadgets: one pty")
			}
			slave, err := loopbackPty()
			if err != nil {
				return nil, fmt.Errorf("usb gadgets: the pty: %w", err)
			}
			g.pty = slave
			continue
		}
		n++
		d := &gadgetDev{kind: parts[0], open: map[net.Conn]bool{}}
		d.Location = GadgetBus<<24 | uint32(n)<<20
		d.ID = DeviceID(d.Location)
		d.Address, d.BCDDevice, d.Configurations = n+1, 0x0100, 1
		d.RegistryID = uint64(0x200000 + n)
		d.Speed = "high"
		rest := parts[1:]
		switch d.kind {
		case "acm":
			d.Vendor, d.Product, d.ProductName, d.Serial = 0x1209, 0x0001, "fev test serial", "FEVACM0001"
			d.Class, d.Interfaces = 2, [][3]uint8{{2, 2, 1}, {10, 0, 0}}
		case "storage":
			if len(rest) == 0 || rest[0] == "" {
				return nil, fmt.Errorf("usb gadgets: %q: storage needs a file", item)
			}
			d.file, rest = rest[0], rest[1:]
			d.Vendor, d.Product, d.ProductName, d.Serial = 0x1209, 0x0002, "fev test drive", "FEVMSC000001"
			d.Interfaces = [][3]uint8{{8, 6, 0x50}}
		case "ether":
			d.Vendor, d.Product, d.ProductName, d.Serial = 0x1209, 0x0003, "fev test ethernet", "FEVECM0001"
			d.Class, d.Interfaces = 0, [][3]uint8{{2, 6, 0}, {10, 0, 0}}
		case "ar9271":
			d.Vendor, d.Product, d.ProductName, d.Serial = 0x0cf3, 0x9271, "fev test AR9271", "12345"
			d.Class, d.Interfaces = 0xff, [][3]uint8{{0xff, 0, 0}}
		case "fido":
			d.Vendor, d.Product, d.ProductName = 0x1209, 0x000f, "fev software key"
			d.Interfaces, d.FIDO = [][3]uint8{{3, 0, 0}}, true
			d.key, d.keys = fido.NewSoftKey(), map[*gadgetKey]bool{}
			go g.keyReports(d)
		default:
			return nil, fmt.Errorf("usb gadgets: %q: no gadget %q (acm, storage, fido, ether, ar9271)", item, d.kind)
		}
		d.VendorName = "fev"
		for _, opt := range rest {
			if opt != "super" || d.kind == "ar9271" || d.kind == "fido" {
				return nil, fmt.Errorf("usb gadgets: %q: unknown option %q", item, opt)
			}
			d.Speed = "super"
		}
		g.devs = append(g.devs, d)
	}
	return g, nil
}

func (g *Gadgets) SerialPorts() []SerialPort {
	if g.pty == "" {
		return nil
	}
	return []SerialPort{{Name: "cu.fevtest", Path: g.pty, Kind: "callout"}, {Name: "tty.fevtest", Path: g.pty, Kind: "tty"}}
}

func (g *Gadgets) List() ([]Device, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := []Device{}
	for _, d := range g.devs {
		if !d.unplugged {
			out = append(out, d.Device)
		}
	}
	return out, nil
}

func (g *Gadgets) find(id string) *gadgetDev {
	for _, d := range g.devs {
		if d.ID == id {
			return d
		}
	}
	return nil
}

func (g *Gadgets) Open(ctx context.Context, want Device) (net.Conn, error) {
	g.mu.Lock()
	d := g.find(want.ID)
	if d == nil || d.unplugged || d.RegistryID != want.RegistryID {
		g.mu.Unlock()
		return nil, fmt.Errorf("USB device %s is not plugged in", want.ID)
	}
	if len(d.open) > 0 {
		g.mu.Unlock()
		return nil, fmt.Errorf("USB device %s is already taken", want.ID)
	}
	if d.key != nil {
		g.mu.Unlock()
		return nil, fmt.Errorf("USB device %s is the stand-in's software key: it is only forwarded", want.ID)
	}
	g.mu.Unlock()
	speed := usbip.SpeedHigh
	if d.Speed == "super" {
		speed = usbip.SpeedSuper
	}
	var dev *gadget.Gadget
	var file *os.File
	switch d.kind {
	case "acm":
		dev = gadget.NewACM(speed)
	case "ether":
		dev = gadget.NewECM(speed)
	case "ar9271":
		var a *gadget.AR9271
		dev, a = gadget.NewAR9271()
		g.mu.Lock()
		d.ar9271 = a
		g.mu.Unlock()
	case "storage":
		f, err := os.OpenFile(d.file, os.O_RDWR, 0)
		if err != nil {
			return nil, err
		}
		dev, _, err = gadget.NewStorage(f, speed)
		if err != nil {
			f.Close()
			return nil, err
		}
		file = f
	}
	g.mu.Lock()
	dev.PID, dev.Product = d.Product, d.ProductName
	g.mu.Unlock()
	ours, theirs, err := socketPair()
	if err != nil {
		if file != nil {
			file.Close()
		}
		return nil, err
	}
	g.mu.Lock()
	d.open[ours] = true
	g.mu.Unlock()
	go func() {
		usbip.Serve(ours, dev, nil)
		ours.Close()
		if file != nil {
			file.Close()
		}
		g.mu.Lock()
		delete(d.open, ours)
		g.mu.Unlock()
	}()
	return theirs, nil
}

func socketPair() (net.Conn, net.Conn, error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, nil, err
	}
	var conns [2]net.Conn
	for i, fd := range fds {
		syscall.CloseOnExec(fd)
		f := os.NewFile(uintptr(fd), "usb gadget")
		c, err := net.FileConn(f)
		f.Close()
		if err != nil {
			if i == 1 {
				conns[0].Close()
			}
			return nil, nil, err
		}
		conns[i] = c
	}
	return conns[0], conns[1], nil
}

func (g *Gadgets) Watch(changed func()) (func(), error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.next++
	n := g.next
	g.watches[n] = changed
	return func() {
		g.mu.Lock()
		delete(g.watches, n)
		g.mu.Unlock()
	}, nil
}

func (g *Gadgets) Unplug(id string) error {
	g.mu.Lock()
	d := g.find(id)
	if d == nil || d.unplugged {
		g.mu.Unlock()
		return fmt.Errorf("no plugged-in gadget %s", id)
	}
	d.unplugged = true
	for c := range d.open {
		c.Close()
	}
	for k := range d.keys {
		k.end()
	}
	watches := g.watchersLocked()
	g.mu.Unlock()
	for _, w := range watches {
		w()
	}
	return nil
}

func (g *Gadgets) Plug(id string) error {
	g.mu.Lock()
	d := g.find(id)
	if d == nil || !d.unplugged {
		g.mu.Unlock()
		return fmt.Errorf("no unplugged gadget %s", id)
	}
	d.unplugged = false
	watches := g.watchersLocked()
	g.mu.Unlock()
	for _, w := range watches {
		w()
	}
	return nil
}

func (g *Gadgets) Reenumerate(id string) error {
	if err := g.Unplug(id); err != nil {
		return err
	}
	g.mu.Lock()
	d := g.find(id)
	d.Product ^= 0x8000
	if name, ok := strings.CutSuffix(d.ProductName, " (bootloader)"); ok {
		d.ProductName = name
	} else {
		d.ProductName += " (bootloader)"
	}
	d.RegistryID += 0x10000
	g.mu.Unlock()
	go func() {
		time.Sleep(100 * time.Millisecond)
		g.Plug(id)
	}()
	return nil
}

func (g *Gadgets) Firmware(id string) (string, error) {
	g.mu.Lock()
	d := g.find(id)
	g.mu.Unlock()
	if d == nil || d.kind != "ar9271" {
		return "", fmt.Errorf("no ar9271 gadget %s", id)
	}
	g.mu.Lock()
	a := d.ar9271
	g.mu.Unlock()
	if a == nil {
		return "none", nil
	}
	if sum, n := a.Firmware(); sum != "" {
		return fmt.Sprintf("%s %d", sum, n), nil
	}
	return "none", nil
}

func (g *Gadgets) Keys() []KeyDevice {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []KeyDevice
	for _, d := range g.devs {
		if d.key != nil && !d.unplugged {
			out = append(out, KeyDevice{ID: d.ID, RegistryID: d.RegistryID, Info: d.key.Info()})
		}
	}
	return out
}

func (g *Gadgets) OpenKey(want KeyDevice) (fido.Key, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	d := g.find(want.ID)
	if d == nil || d.key == nil || d.unplugged {
		return nil, fmt.Errorf("the security key %s is not plugged in", want.ID)
	}
	k := &gadgetKey{SoftKey: d.key, in: make(chan []byte, 256), gone: make(chan struct{})}
	d.keys[k] = true
	k.forget = func() {
		g.mu.Lock()
		delete(d.keys, k)
		g.mu.Unlock()
	}
	return k, nil
}

func (g *Gadgets) keyReports(d *gadgetDev) {
	for {
		r, err := d.key.Recv(context.Background())
		if err != nil {
			return
		}
		g.mu.Lock()
		for k := range d.keys {
			select {
			case k.in <- r:
			default:
			}
		}
		g.mu.Unlock()
	}
}

type gadgetKey struct {
	*fido.SoftKey
	in     chan []byte
	gone   chan struct{}
	once   sync.Once
	forget func()
}

func (k *gadgetKey) end() { k.once.Do(func() { close(k.gone) }) }

func (k *gadgetKey) Recv(ctx context.Context) ([]byte, error) {
	select {
	case r := <-k.in:
		return r, nil
	case <-k.gone:
		return nil, errors.New("fido: the key is gone")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (k *gadgetKey) isGone() bool {
	select {
	case <-k.gone:
		return true
	default:
		return false
	}
}

func (k *gadgetKey) Send(r []byte) error {
	if k.isGone() {
		return errors.New("fido: the key is gone")
	}
	return k.SoftKey.Send(r)
}

func (k *gadgetKey) Close() error {
	k.end()
	k.forget()
	return nil
}

func (g *Gadgets) watchersLocked() []func() {
	var out []func()
	for _, w := range g.watches {
		out = append(out, w)
	}
	return out
}

func (g *Gadgets) Serve(l net.Listener) error {
	for {
		c, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go func() {
			defer c.Close()
			sc := bufio.NewScanner(c)
			for sc.Scan() {
				verb, id, _ := strings.Cut(strings.TrimSpace(sc.Text()), " ")
				var err error
				switch verb {
				case "unplug":
					err = g.Unplug(id)
				case "plug":
					err = g.Plug(id)
				case "reenumerate":
					err = g.Reenumerate(id)
				case "firmware":
					var said string
					if said, err = g.Firmware(id); err == nil {
						fmt.Fprintf(c, "ok %s\n", said)
						continue
					}
				default:
					err = fmt.Errorf("no verb %q (unplug, plug, reenumerate, firmware)", verb)
				}
				if err != nil {
					fmt.Fprintf(c, "err %v\n", err)
				} else {
					fmt.Fprintln(c, "ok")
				}
			}
		}()
	}
}
