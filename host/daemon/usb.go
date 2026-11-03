package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fev/host/docker/vsock"
	"fev/host/usb"
	"fev/host/usb/fido"
	"fev/host/usb/serial"
	"fev/proto/agent"
	api "fev/proto/daemon"
	"fev/proto/jsonrpc"
	"fev/proto/relay"
)

type USB struct {
	Source    usb.Source
	Serial    func() []usb.SerialPort
	Keys      func() []usb.KeyDevice
	OpenKey   func(usb.KeyDevice) (fido.Key, error)
	Isolated  func(name string) bool
	Machine   func(name string) (exists, running bool)
	FollowFor time.Duration
	Control   func() error

	host Host
	log  *slog.Logger
	stop func()

	mu            sync.Mutex
	attached      map[string]*usbAttachment
	ports         []agent.USBPort
	boot          string
	lastErr       map[string]usbErr
	held          map[string]bool
	follows       map[uint32]usbFollow
	reattaching   sync.Mutex
	reattachAgain atomic.Bool
	serialMu      sync.Mutex
	serialTold    string
	keysMu        sync.Mutex
	keysTold      string
}

type usbAttachment struct {
	dev             usb.Device
	machine         string
	state           string
	port            agent.USBPort
	device, relayed net.Conn
	done            chan struct{}
	ended           sync.Once
	cancel          context.CancelCauseFunc
	closed          atomic.Bool
}

func (a *usbAttachment) finish() { a.ended.Do(func() { close(a.done) }) }

type usbErr struct {
	msg, machine string
}

type usbFollow struct {
	machine string
	until   time.Time
}

const usbFollowWindow = 30 * time.Second

var errDetachedWhileAttaching = errors.New("detached before it was attached")

const usbAttachBound = 30 * time.Second

const usbOpenBound = 2 * time.Minute

func (u *USB) Name() string    { return "usb" }
func (u *USB) Marks() []string { return nil }

func (u *USB) Start(h Host) error {
	u.host, u.log = h, h.Log()
	if u.Control != nil {
		if err := u.Control(); err != nil {
			return err
		}
	}
	u.attached = map[string]*usbAttachment{}
	u.lastErr = map[string]usbErr{}
	u.held = map[string]bool{}
	u.follows = map[uint32]usbFollow{}
	h.Handle(api.MethodUSBList, func(ctx context.Context, _ json.RawMessage) (any, error) {
		return u.list()
	})
	h.Handle(api.MethodUSBInfo, func(ctx context.Context, params json.RawMessage) (any, error) {
		p, err := jsonrpc.Bind[api.USBInfoParams](params)
		if err != nil {
			return nil, err
		}
		l, err := u.list()
		if err != nil {
			return nil, err
		}
		d, err := findUSB(l.Devices, p.ID)
		if err != nil {
			return nil, err
		}
		return d, nil
	})
	h.Handle(api.MethodUSBAttach, func(ctx context.Context, params json.RawMessage) (any, error) {
		p, err := jsonrpc.Bind[api.USBAttachParams](params)
		if err != nil {
			return nil, err
		}
		return u.attach(ctx, p, false)
	})
	h.Handle(api.MethodUSBDetach, func(ctx context.Context, params json.RawMessage) (any, error) {
		p, err := jsonrpc.Bind[api.USBDetachParams](params)
		if err != nil {
			return nil, err
		}
		return api.Empty{}, u.detach(ctx, p)
	})
	h.Handle(api.MethodSerialList, func(context.Context, json.RawMessage) (any, error) {
		l := api.SerialList{Devices: []api.SerialPort{}}
		if u.Serial != nil {
			for _, p := range u.Serial() {
				l.Devices = append(l.Devices, api.SerialPort{Name: p.Name, Path: p.Path, Kind: p.Kind})
			}
		}
		return l, nil
	})
	if u.Source != nil {
		stop, err := u.Source.Watch(func() {
			u.publish()
			go u.reattach()
			go u.forwardSerial()
			go u.forwardKeys()
		})
		if err != nil {
			u.log.Warn("usb: no notifications of the Mac's devices", "err", err)
		} else {
			u.stop = stop
		}
	}
	return nil
}

func (u *USB) StateChanged(st api.Status) {
	if st.State != api.StateRunning || st.BootID == "" {
		if st.State == api.StateStopped {
			u.mu.Lock()
			had := len(u.ports) > 0
			u.ports, u.boot = nil, ""
			u.mu.Unlock()
			if had {
				go u.publish()
			}
		}
		return
	}
	vm, ok := u.host.VM()
	if !ok || vm.Agent() == nil || vm.BootID() != st.BootID {
		return
	}
	u.follow(vm)
	go u.reattach()
}

func (u *USB) follow(vm VM) {
	u.mu.Lock()
	if u.boot == vm.BootID() {
		u.mu.Unlock()
		return
	}
	u.boot = vm.BootID()
	u.ports = nil
	clear(u.lastErr)
	clear(u.held)
	u.mu.Unlock()
	boot := vm.BootID()
	vm.Agent().OnSerialStreamRequest(u.serialRequest(vm))
	vm.Agent().OnKeyStreamRequest(u.keyRequest(vm))
	go u.forwardSerial()
	go u.forwardKeys()
	vm.Agent().OnUSBChanged(func(l agent.USBList) {
		u.mu.Lock()
		if u.boot != boot {
			u.mu.Unlock()
			return
		}
		u.ports = l.Ports
		for _, a := range u.attached {
			for _, p := range l.Ports {
				if p.Port == a.port.Port && p.ID == a.dev.ID {
					a.port = p
				}
			}
		}
		u.mu.Unlock()
		u.publish()
	})
}

func (u *USB) MachineState(st agent.MachineState) {
	if st.Removed || st.State != agent.MachineRunning {
		return
	}
	u.mu.Lock()
	for id, e := range u.lastErr {
		if e.machine == st.Name {
			delete(u.lastErr, id)
		}
	}
	u.mu.Unlock()
	go u.reattach()
}

func (u *USB) ConfigChanged(ch api.ConfigChange) {
	switch ch.Key {
	case api.KeySerialForward:
		go u.forwardSerial()
		go u.publish()
	case api.KeyKeysForward:
		go u.forwardKeys()
		go u.publish()
	}
}

func (u *USB) serialNames() []string {
	names := []string{}
	if u.Serial == nil || !u.host.Config().Bool(api.KeySerialForward) {
		return names
	}
	for _, p := range u.Serial() {
		if agent.CheckSerialPort(p.Name) == nil && len(names) < agent.MaxSerialPorts {
			names = append(names, p.Name)
		}
	}
	sort.Strings(names)
	return names
}

func (u *USB) forwardSerial() {
	u.serialMu.Lock()
	defer u.serialMu.Unlock()
	vm, ok := u.host.VM()
	if !ok || vm.Agent() == nil || u.host.Status().State != api.StateRunning {
		return
	}
	names := u.serialNames()
	key := vm.BootID() + " " + strings.Join(names, " ")
	if key == u.serialTold {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got, err := vm.Agent().SerialSet(ctx, names)
	if err != nil {
		if !agent.IsNotImplemented(err) {
			u.log.Warn("usb: the guest's serial ports", "err", err)
		}
		return
	}
	u.serialTold = key
	u.log.Info("usb: serial ports forwarded", "ports", strings.Join(got.Ports, " "))
}

func (u *USB) serialRequest(vm VM) func(agent.StreamRequest) {
	return func(req agent.StreamRequest) {
		if (relay.Request{Kind: relay.Stream, Target: req.Token}).Validate() != nil {
			return
		}
		go func() {
			path := ""
			if u.Serial != nil && u.host.Config().Bool(api.KeySerialForward) {
				for _, p := range u.Serial() {
					if p.Name == req.Port {
						path = p.Path
					}
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if path == "" {
				vm.Agent().StreamRefuse(ctx, req.Token, "the Mac has no serial port "+clip(req.Port, 64))
				return
			}
			conn, err := vsock.Relay{Path: vm.VsockPath(relay.Port)}.Open(ctx, relay.Request{Kind: relay.Stream, Target: req.Token})
			if err != nil {
				u.log.Warn("usb: a serial port's stream", "port", req.Port, "err", err)
				return
			}
			defer conn.Close()
			u.log.Info("usb: serial port opened by Linux", "port", req.Port)
			err = serial.Relay(conn, path, func(string, ...any) {})
			u.log.Info("usb: serial port closed by Linux", "port", req.Port, "err", err)
		}()
	}
}

func (u *USB) forwardedKeys() []usb.KeyDevice {
	if u.Keys == nil || !u.host.Config().Bool(api.KeyKeysForward) {
		return nil
	}
	u.mu.Lock()
	attached := map[string]bool{}
	for id := range u.attached {
		attached[id] = true
	}
	u.mu.Unlock()
	var out []usb.KeyDevice
	for _, k := range u.Keys() {
		info := agent.KeyInfo{ID: k.ID, Name: k.Info.Name, Serial: k.Info.Serial, Descriptor: k.Info.Descriptor}
		if !attached[k.ID] && agent.CheckKey(info) == nil && len(out) < agent.MaxKeys {
			out = append(out, k)
		}
	}
	return out
}

func (u *USB) forwardKeys() {
	u.keysMu.Lock()
	defer u.keysMu.Unlock()
	vm, ok := u.host.VM()
	if !ok || vm.Agent() == nil || u.host.Status().State != api.StateRunning {
		return
	}
	keys := []agent.KeyInfo{}
	for _, k := range u.forwardedKeys() {
		i := k.Info
		keys = append(keys, agent.KeyInfo{ID: k.ID, Name: i.Name, Vendor: i.Vendor, Product: i.Product, Version: i.Version, Serial: i.Serial, Descriptor: i.Descriptor})
	}
	b, _ := json.Marshal(keys)
	told := vm.BootID() + " " + string(b)
	if told == u.keysTold {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got, err := vm.Agent().KeysSet(ctx, keys)
	if err != nil {
		if !agent.IsNotImplemented(err) {
			u.log.Warn("usb: the guest's security keys", "err", err)
		}
		return
	}
	u.keysTold = told
	var nodes []string
	for _, k := range got.Keys {
		nodes = append(nodes, k.ID+"="+k.Node)
	}
	u.log.Info("usb: security keys forwarded", "keys", strings.Join(nodes, " "))
}

func (u *USB) keyRequest(vm VM) func(agent.StreamRequest) {
	return func(req agent.StreamRequest) {
		if (relay.Request{Kind: relay.Stream, Target: req.Token}).Validate() != nil {
			return
		}
		go func() {
			var key *usb.KeyDevice
			for _, k := range u.forwardedKeys() {
				if k.ID == req.Port {
					key = &k
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if key == nil || u.OpenKey == nil {
				vm.Agent().StreamRefuse(ctx, req.Token, "the Mac has no security key "+clip(req.Port, 64))
				return
			}
			k, err := u.OpenKey(*key)
			if err != nil {
				u.log.Warn("usb: a security key", "key", key.ID, "err", err)
				vm.Agent().StreamRefuse(ctx, req.Token, clip(err.Error(), 200))
				return
			}
			defer k.Close()
			conn, err := vsock.Relay{Path: vm.VsockPath(relay.Port)}.Open(ctx, relay.Request{Kind: relay.Stream, Target: req.Token})
			if err != nil {
				u.log.Warn("usb: a security key's stream", "key", key.ID, "err", err)
				return
			}
			defer conn.Close()
			u.log.Debug("usb: security key opened by Linux", "key", key.ID)
			err = fido.Relay(conn, k)
			u.log.Debug("usb: security key closed by Linux", "key", key.ID, "err", err)
		}()
	}
}

func (u *USB) Close() {
	if u.stop != nil {
		u.stop()
	}
	u.mu.Lock()
	var all []*usbAttachment
	for _, a := range u.attached {
		all = append(all, a)
	}
	u.mu.Unlock()
	for _, a := range all {
		a.close()
	}
}

func (u *USB) publish() {
	l, err := u.list()
	if err != nil {
		u.log.Debug("usb: the list for usb.changed", "err", err)
		return
	}
	u.host.PublishUSB(api.USBChanged{USBList: l})
}

func (u *USB) list() (api.USBList, error) {
	l := api.USBList{Devices: []api.USBDevice{}, Ports: []api.USBPort{}}
	var devs []usb.Device
	if u.Source != nil {
		var err error
		if devs, err = u.Source.List(); err != nil {
			return l, jsonrpc.Errorf(api.CodeFailed, "the Mac's USB devices: %v", err)
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	present := map[string]bool{}
	for _, d := range devs {
		present[d.ID] = true
		if d.Hub {
			continue
		}
		l.Devices = append(l.Devices, u.viewLocked(d))
	}
	for id := range u.lastErr {
		if !present[id] {
			delete(u.lastErr, id)
		}
	}
	for id := range u.held {
		if !present[id] {
			delete(u.held, id)
		}
	}
	sort.Slice(l.Devices, func(i, j int) bool { return l.Devices[i].ID < l.Devices[j].ID })
	for _, p := range u.ports {
		l.Ports = append(l.Ports, api.USBPort{Port: p.Port, ID: p.ID, State: p.State, Speed: p.Speed, Machine: p.Machine, BusID: p.BusID, Nodes: p.Nodes})
	}
	for _, a := range u.attached {
		if a.port.Port != 0 && !slices.ContainsFunc(l.Ports, func(p api.USBPort) bool { return p.Port == a.port.Port }) {
			l.Ports = append(l.Ports, api.USBPort{Port: a.port.Port, ID: a.dev.ID, State: a.state, Speed: a.dev.GuestSpeed(), Machine: a.machine, BusID: a.port.BusID, Nodes: a.port.Nodes})
		}
	}
	sort.Slice(l.Ports, func(i, j int) bool { return l.Ports[i].Port < l.Ports[j].Port })
	return l, nil
}

func (u *USB) viewLocked(d usb.Device) api.USBDevice {
	v := api.USBDevice{
		ID: d.ID, Vendor: d.Vendor, Product: d.Product, VendorName: d.VendorName, ProductName: d.ProductName,
		Serial: d.Serial, Speed: d.Speed, Class: d.Class, SubClass: d.SubClass, Protocol: d.Protocol,
		Bus: int(d.Location >> 24), Address: d.Address, BCDDevice: d.BCDDevice, Configurations: d.Configurations,
		Interfaces: []api.USBInterface{}, BuiltIn: d.BuiltIn,
		SerialPorts: d.SerialPorts, FIDO: d.FIDO, State: api.USBNotShared, Error: u.lastErr[d.ID].msg,
	}
	for _, i := range d.Interfaces {
		v.Interfaces = append(v.Interfaces, api.USBInterface{Class: i[0], Subclass: i[1], Protocol: i[2]})
	}
	for _, s := range u.host.Config().List(api.KeyUSBRemembered) {
		if r, err := api.ParseUSBRemembered(s); err == nil && r.Matches(v) {
			v.Remembered = true
		}
	}
	cfg := u.host.Config()
	if len(d.SerialPorts) > 0 && cfg.Bool(api.KeySerialForward) || d.FIDO && cfg.Bool(api.KeyKeysForward) {
		v.State = api.USBForwarded
	}
	if a := u.attached[d.ID]; a != nil {
		v.State, v.Port, v.Machine = a.state, a.port.Port, a.machine
		v.BusID, v.Drivers, v.Nodes, v.Netdevs = a.port.BusID, a.port.Drivers, a.port.Nodes, a.port.Netdevs
	}
	return v
}

func findUSB(devs []api.USBDevice, id string) (api.USBDevice, error) {
	for _, d := range devs {
		if d.ID == id {
			return d, nil
		}
	}
	if v, p, ok := strings.Cut(id, ":"); ok {
		vid, err1 := strconv.ParseUint(v, 16, 16)
		pid, err2 := strconv.ParseUint(p, 16, 16)
		if err1 == nil && err2 == nil {
			var found []api.USBDevice
			for _, d := range devs {
				if d.Vendor == uint16(vid) && d.Product == uint16(pid) {
					found = append(found, d)
				}
			}
			switch len(found) {
			case 1:
				return found[0], nil
			case 0:
			default:
				var ids []string
				for _, d := range found {
					ids = append(ids, d.ID)
				}
				return api.USBDevice{}, jsonrpc.Errorf(api.CodeFailed, "%d USB devices are %s: name one by its ID (%s)", len(found), id, strings.Join(ids, ", "))
			}
		}
	}
	return api.USBDevice{}, jsonrpc.Errorf(api.CodeFailed, "USB device %q not found", id)
}

func hasUSB(devs []api.USBDevice, id string) bool {
	var vid, pid uint64
	v, p, byIDs := strings.Cut(id, ":")
	if byIDs {
		var err1, err2 error
		vid, err1 = strconv.ParseUint(v, 16, 16)
		pid, err2 = strconv.ParseUint(p, 16, 16)
		byIDs = err1 == nil && err2 == nil
	}
	for _, d := range devs {
		if d.ID == id || byIDs && d.Vendor == uint16(vid) && d.Product == uint16(pid) {
			return true
		}
	}
	return false
}

func (u *USB) attach(ctx context.Context, p api.USBAttachParams, auto bool) (api.USBDevice, error) {
	if p.Machine != "" {
		if err := relay.CheckMachineName(p.Machine); err != nil {
			return api.USBDevice{}, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "%v", err)
		}
		if u.Machine != nil {
			switch exists, running := u.Machine(p.Machine); {
			case !exists:
				return api.USBDevice{}, jsonrpc.Errorf(api.CodeNoMachine, "no machine %q", p.Machine)
			case !running:
				return api.USBDevice{}, jsonrpc.Errorf(api.CodeNoMachine, "the machine %s is not running: start it first", p.Machine)
			}
		}
		if u.Isolated != nil && u.Isolated(p.Machine) {
			return api.USBDevice{}, jsonrpc.Errorf(api.CodeFailed, "%s is an isolated machine: it is given no USB devices", p.Machine)
		}
	}
	if u.Source == nil {
		return api.USBDevice{}, jsonrpc.Errorf(api.CodeFailed, "this daemon has no USB devices")
	}
	devs, err := u.Source.List()
	if err != nil {
		return api.USBDevice{}, jsonrpc.Errorf(api.CodeFailed, "the Mac's USB devices: %v", err)
	}
	u.mu.Lock()
	var views []api.USBDevice
	for _, d := range devs {
		if !d.Hub {
			views = append(views, u.viewLocked(d))
		}
	}
	u.mu.Unlock()
	if !hasUSB(views, p.ID) {
		return api.USBDevice{}, jsonrpc.Errorf(api.CodeFailed, "USB device %s is not attachable", p.ID)
	}
	view, err := findUSB(views, p.ID)
	if err != nil {
		return api.USBDevice{}, err
	}
	var dev usb.Device
	for _, d := range devs {
		if d.ID == view.ID {
			dev = d
		}
	}
	name := deviceName(dev)
	switch {
	case dev.BuiltIn:
		return api.USBDevice{}, jsonrpc.Errorf(api.CodeFailed, "%s is built into the Mac: it is never given to Linux", name)
	case (len(dev.SerialPorts) > 0 || dev.FIDO) && !p.Confirm:
		return api.USBDevice{}, jsonrpc.Errorf(api.CodeFailed, "%s is forwarded: Linux uses it while macOS keeps it. Attaching it takes it from macOS; confirm to go on", name)
	}
	u.mu.Lock()
	if a := u.attached[dev.ID]; a != nil {
		u.mu.Unlock()
		if a.state == api.USBAttaching {
			return api.USBDevice{}, jsonrpc.Errorf(api.CodeFailed, "%s is being attached", name)
		}
		return api.USBDevice{}, jsonrpc.Errorf(api.CodeFailed, "%s is already attached (port %d)", name, a.port.Port)
	}
	actx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	a := &usbAttachment{dev: dev, machine: p.Machine, state: api.USBAttaching, done: make(chan struct{}), cancel: cancel}
	u.attached[dev.ID] = a
	delete(u.lastErr, dev.ID)
	if !auto {
		delete(u.held, dev.ID)
	}
	u.mu.Unlock()
	u.publish()
	if err := u.give(actx, a); err != nil {
		detached := errors.Is(context.Cause(actx), errDetachedWhileAttaching)
		u.mu.Lock()
		if u.attached[dev.ID] == a {
			delete(u.attached, dev.ID)
		}
		if detached {
			err = errDetachedWhileAttaching
		} else {
			u.lastErr[dev.ID] = usbErr{err.Error(), p.Machine}
		}
		u.mu.Unlock()
		a.close()
		a.finish()
		u.publish()
		u.log.Warn("usb: attach failed", "device", dev.ID, "name", name, "err", err)
		var e *jsonrpc.Error
		if errors.As(err, &e) {
			return api.USBDevice{}, err
		}
		return api.USBDevice{}, jsonrpc.Errorf(api.CodeFailed, "%s: %v", name, err)
	}
	if p.Remember {
		u.mu.Lock()
		v := u.viewLocked(dev)
		u.mu.Unlock()
		if err := u.remember(api.RememberedOf(v, p.Machine)); err != nil {
			u.log.Warn("usb: not remembered", "device", dev.ID, "err", err)
		}
	}
	u.mu.Lock()
	v := u.viewLocked(dev)
	u.mu.Unlock()
	u.publish()
	u.log.Info("usb: attached", "device", dev.ID, "name", name, "port", v.Port, "machine", p.Machine, "busid", v.BusID)
	return v, nil
}

func (u *USB) remember(r api.USBRemembered) error {
	next := []string{}
	for _, s := range u.host.Config().List(api.KeyUSBRemembered) {
		old, err := api.ParseUSBRemembered(s)
		if err == nil && old.Vendor == r.Vendor && old.Product == r.Product && old.Serial == r.Serial && old.ID == r.ID {
			continue
		}
		next = append(next, s)
	}
	next = append(next, r.String())
	_, err := u.host.Config().Set(map[string]any{api.KeyUSBRemembered: toAnyList(next)})
	return err
}

func (u *USB) forget(d api.USBDevice) error {
	cur := u.host.Config().List(api.KeyUSBRemembered)
	next := []string{}
	for _, s := range cur {
		if r, err := api.ParseUSBRemembered(s); err == nil && r.Matches(d) {
			continue
		}
		next = append(next, s)
	}
	if len(next) == len(cur) {
		return nil
	}
	_, err := u.host.Config().Set(map[string]any{api.KeyUSBRemembered: toAnyList(next)})
	return err
}

func toAnyList(list []string) []any {
	out := make([]any, len(list))
	for i, v := range list {
		out[i] = v
	}
	return out
}

func (u *USB) reattach() {
	if !u.reattaching.TryLock() {
		u.reattachAgain.Store(true)
		return
	}
	defer u.reattaching.Unlock()
	for {
		u.reattachAgain.Store(false)
		u.reattachOnce()
		if !u.reattachAgain.Load() {
			return
		}
	}
}

func (u *USB) reattachOnce() {
	if u.Source == nil || u.host.Status().State != api.StateRunning {
		return
	}
	var remembered []api.USBRemembered
	for _, s := range u.host.Config().List(api.KeyUSBRemembered) {
		if r, err := api.ParseUSBRemembered(s); err == nil {
			remembered = append(remembered, r)
		}
	}
	devs, err := u.Source.List()
	if err != nil {
		return
	}
	u.mu.Lock()
	now := time.Now()
	for loc, f := range u.follows {
		if now.After(f.until) {
			delete(u.follows, loc)
		}
	}
	if len(remembered) == 0 && len(u.follows) == 0 {
		u.mu.Unlock()
		return
	}
	type want struct {
		id, machine, why string
	}
	var wants []want
	for _, dev := range devs {
		if dev.Hub || dev.BuiltIn {
			continue
		}
		d := u.viewLocked(dev)
		if d.State == api.USBAttached || d.State == api.USBAttaching || d.Error != "" {
			continue
		}
		if f, ok := u.follows[dev.Location]; ok {
			delete(u.follows, dev.Location)
			wants = append(wants, want{d.ID, f.machine, "a device that came back where one left Linux"})
			continue
		}
		if u.held[d.ID] {
			continue
		}
		for _, r := range remembered {
			if r.Matches(d) {
				wants = append(wants, want{d.ID, r.Machine, "a remembered device"})
				break
			}
		}
	}
	u.mu.Unlock()
	for _, w := range wants {
		if w.machine != "" && u.Machine != nil {
			if _, running := u.Machine(w.machine); !running {
				continue
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), usbOpenBound+usbAttachBound)
		_, err := u.attach(ctx, api.USBAttachParams{ID: w.id, Machine: w.machine, Confirm: true}, true)
		cancel()
		if err != nil {
			u.log.Warn("usb: not attached by itself", "device", w.id, "what", w.why, "err", err)
		}
	}
}

func deviceName(d usb.Device) string {
	if d.ProductName != "" {
		return fmt.Sprintf("%s (%s)", d.ProductName, d.ID)
	}
	return fmt.Sprintf("USB device %04x:%04x (%s)", d.Vendor, d.Product, d.ID)
}

func (u *USB) give(ctx context.Context, a *usbAttachment) error {
	if err := u.host.StartAsked(); err != nil {
		return jsonrpc.Errorf(api.CodeShuttingDown, "%v", err)
	}
	st, err := u.host.WaitStatus(ctx, func(st api.Status) bool { return st.State == api.StateRunning || st.State == api.StateStopped })
	if err != nil {
		return err
	}
	vm, ok := u.host.VM()
	if st.State != api.StateRunning || !ok || vm.Agent() == nil {
		why := st.Error
		if why == "" {
			why = "it was stopped before it was running"
		}
		return fmt.Errorf("the VM did not start: %s", why)
	}
	u.follow(vm)
	octx, cancel := context.WithTimeout(ctx, usbOpenBound)
	device, err := u.Source.Open(octx, a.dev)
	cancel()
	if err != nil {
		return err
	}
	a.device = device
	actx, cancel := context.WithTimeout(ctx, usbAttachBound)
	defer cancel()
	ended := make(chan agent.OperationProgress, 1)
	op, err := vm.Agent().USBAttach(actx, agent.USBAttachParams{
		ID: a.dev.ID, Speed: a.dev.GuestSpeed(), Vendor: a.dev.Vendor, Product: a.dev.Product,
		Name: a.dev.ProductName, DevID: a.dev.DevID(), Machine: a.machine,
	}, func(p agent.OperationProgress) {
		if p.State != agent.OperationRunning {
			ended <- p
		}
	})
	if err != nil {
		if agent.IsNoMachine(err) {
			return jsonrpc.Errorf(api.CodeNoMachine, "the machine %s is not running: start it first", a.machine)
		}
		return guestCallError(err)
	}
	relayed, err := vsock.Relay{Path: vm.VsockPath(relay.Port)}.Open(actx, relay.Request{Kind: relay.Stream, Target: op.Token})
	if err != nil {
		return fmt.Errorf("the guest's stream: %w", err)
	}
	a.relayed = relayed
	go u.carry(a)
	select {
	case p := <-ended:
		if p.State != agent.OperationDone {
			return fmt.Errorf("the guest did not take it: %s", p.Error)
		}
		port, err := jsonrpc.Bind[agent.USBPort](p.Result)
		if err != nil {
			return err
		}
		u.mu.Lock()
		a.port, a.state = port, api.USBAttached
		u.mu.Unlock()
		return nil
	case <-a.done:
		return errors.New("the device's stream ended while the guest took it")
	case <-actx.Done():
		vm.Agent().OperationCancel(context.Background(), op.ID)
		return fmt.Errorf("the guest did not take it within %v", usbAttachBound)
	}
}

func guestCallError(err error) error {
	var e *jsonrpc.Error
	if errors.As(err, &e) {
		return jsonrpc.Errorf(api.CodeFailed, "%s", e.Message)
	}
	return err
}

func (u *USB) carry(a *usbAttachment) {
	var wg sync.WaitGroup
	var first sync.Once
	deviceFirst := false
	wg.Add(2)
	copyOne := func(dst, src net.Conn) {
		defer wg.Done()
		io.Copy(dst, src)
		first.Do(func() { deviceFirst = src == a.device })
		a.device.Close()
		a.relayed.Close()
	}
	go copyOne(a.device, a.relayed)
	go copyOne(a.relayed, a.device)
	wg.Wait()
	left := false
	if deviceFirst && !a.closed.Load() {
		if devs, err := u.Source.List(); err == nil {
			left = !slices.ContainsFunc(devs, func(d usb.Device) bool { return d.ID == a.dev.ID && d.RegistryID == a.dev.RegistryID })
		}
	}
	u.mu.Lock()
	gone := u.attached[a.dev.ID] == a
	if gone {
		delete(u.attached, a.dev.ID)
		if left && a.state == api.USBAttached {
			window := u.FollowFor
			if window == 0 {
				window = usbFollowWindow
			}
			u.follows[a.dev.Location] = usbFollow{machine: a.machine, until: time.Now().Add(window)}
		}
	}
	u.mu.Unlock()
	a.finish()
	if gone {
		u.log.Info("usb: given back to macOS", "device", a.dev.ID, "name", deviceName(a.dev), "left", left)
		u.publish()
		if left {
			go u.reattach()
		}
	}
}

func (a *usbAttachment) close() {
	a.closed.Store(true)
	if a.device != nil {
		a.device.Close()
	}
	if a.relayed != nil {
		a.relayed.Close()
	}
}

const usbDetachBound = 5 * time.Second

func (u *USB) detach(ctx context.Context, p api.USBDetachParams) error {
	u.mu.Lock()
	var a *usbAttachment
	port, byPort := api.USBPortNumber(p.ID)
	for _, x := range u.attached {
		if (byPort && x.port.Port == port) || x.dev.ID == p.ID {
			a = x
		}
	}
	guestHas := byPort && slices.ContainsFunc(u.ports, func(gp agent.USBPort) bool { return gp.Port == port })
	u.mu.Unlock()
	if p.Forget && !byPort {
		if l, err := u.list(); err == nil {
			if d, err := findUSB(l.Devices, p.ID); err == nil {
				if err := u.forget(d); err != nil {
					return err
				}
				if a == nil {
					u.publish()
					return nil
				}
			}
		}
	}
	if a == nil && !byPort {
		return jsonrpc.Errorf(api.CodeFailed, "USB device %q is not attached", p.ID)
	}
	if a != nil {
		port = a.port.Port
	}
	if byPort && (port < 1 || port > agent.USBPorts) {
		return jsonrpc.Errorf(api.CodeFailed, "no USB port %d: the guest's ports are 1 to %d", port, agent.USBPorts)
	}
	if vm, ok := u.host.VM(); ok && vm.Agent() != nil && port != 0 && (a != nil || guestHas) {
		dctx, cancel := context.WithTimeout(ctx, usbDetachBound)
		err := vm.Agent().USBDetach(dctx, port)
		cancel()
		if err != nil {
			u.log.Warn("usb: the guest's detach", "port", port, "err", err)
		}
	}
	if a == nil {
		return nil
	}
	u.mu.Lock()
	u.held[a.dev.ID] = true
	attaching := a.state == api.USBAttaching
	u.mu.Unlock()
	if attaching {
		a.cancel(errDetachedWhileAttaching)
	}
	select {
	case <-a.done:
	case <-time.After(usbDetachBound):
		a.close()
		<-a.done
	}
	return nil
}
