package standin

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"sync"
	"time"

	api "fev/proto/agent"
	"fev/proto/hidfwd"
	"fev/proto/jsonrpc"
	"fev/proto/relay"
	"fev/proto/serialfwd"
	"fev/proto/usbip"
)

type usbState struct {
	mu     sync.Mutex
	ports  map[int]*standinPort
	tokens map[string]*standinPort
	serial []string
	keys   []api.KeyInfo
}

type standinPort struct {
	api.USBPort
	devid    uint32
	conn     net.Conn
	attached chan error
}

const usbStreamWait = 10 * time.Second

func (a *Agent) usbTable() *usbState {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.usb == nil {
		a.usb = &usbState{ports: map[int]*standinPort{}, tokens: map[string]*standinPort{}}
	}
	return a.usb
}

func (a *Agent) usbCall(ctx context.Context, c *jsonrpc.Conn, method string, params json.RawMessage) (any, error) {
	u := a.usbTable()
	switch method {
	case api.MethodSerialSet:
		p, err := jsonrpc.Bind[api.SerialSetParams](params)
		if err != nil {
			return nil, err
		}
		for _, n := range p.Ports {
			if err := api.CheckSerialPort(n); err != nil {
				return nil, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "%v", err)
			}
		}
		u.mu.Lock()
		u.serial = append([]string{}, p.Ports...)
		sort.Strings(u.serial)
		got := append([]string{}, u.serial...)
		u.mu.Unlock()
		return api.SerialSet{Ports: got}, nil
	case api.MethodKeysSet:
		p, err := jsonrpc.Bind[api.KeysSetParams](params)
		if err != nil {
			return nil, err
		}
		out := []api.KeyNode{}
		for i, k := range p.Keys {
			if err := api.CheckKey(k); err != nil {
				return nil, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "%v", err)
			}
			out = append(out, api.KeyNode{ID: k.ID, Node: fmt.Sprintf("hidraw%d", i)})
		}
		u.mu.Lock()
		u.keys = append([]api.KeyInfo{}, p.Keys...)
		u.mu.Unlock()
		return api.KeysSet{Keys: out}, nil
	case api.MethodUSBList:
		return u.list(), nil
	case api.MethodUSBDetach:
		p, err := jsonrpc.Bind[api.USBDetachParams](params)
		if err != nil {
			return nil, err
		}
		if p.Port < 1 || p.Port > api.USBPorts {
			return nil, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "usb.detach: no port %d", p.Port)
		}
		u.mu.Lock()
		port := u.ports[p.Port]
		u.mu.Unlock()
		if port != nil && port.conn != nil {
			port.conn.Close()
		}
		return api.Empty{}, nil
	}
	p, err := jsonrpc.Bind[api.USBAttachParams](params)
	if err != nil {
		return nil, err
	}
	if err := api.CheckUSBAttach(p); err != nil {
		return nil, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "%v", err)
	}
	if p.Machine != "" {
		m := a.machines()
		m.mu.Lock()
		fm := m.byName[p.Machine]
		running := fm != nil && fm.Info.State == api.MachineRunning
		isolated := fm != nil && fm.Config.Isolated
		m.mu.Unlock()
		switch {
		case isolated:
			return nil, jsonrpc.Errorf(api.CodeFailed, "%s: an isolated machine is given no devices", p.Machine)
		case !running:
			return nil, jsonrpc.Errorf(api.CodeNoMachine, "%s: no such running machine", p.Machine)
		}
	}
	port, err := u.reserve(p)
	if err != nil {
		return nil, jsonrpc.Errorf(api.CodeFailed, "%v", err)
	}
	a.usbNotify()
	m := a.machines()
	op := m.startOp(c, method, nil)
	token := newToken()
	u.mu.Lock()
	u.tokens[token] = port
	u.mu.Unlock()
	jsonrpc.AfterReply(ctx, func() {
		go func() {
			defer m.endOp(op)
			var err error
			select {
			case err = <-port.attached:
			case <-time.After(usbStreamWait):
				err = fmt.Errorf("nobody attached the operation's stream within %v", usbStreamWait)
			case <-op.ctx.Done():
				err = op.ctx.Err()
			}
			u.mu.Lock()
			delete(u.tokens, token)
			u.mu.Unlock()
			if err != nil {
				u.drop(port)
				a.usbNotify()
				op.fail("", err)
				return
			}
			u.mu.Lock()
			result, _ := json.Marshal(port.USBPort)
			u.mu.Unlock()
			a.usbNotify()
			op.progress(api.OperationProgress{State: api.OperationDone, Result: result})
		}()
	})
	return api.Operation{ID: op.id, Token: token}, nil
}

func (u *usbState) reserve(p api.USBAttachParams) (*standinPort, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	super := p.Speed == api.USBSpeedSuper
	for n := 1; n <= api.USBPorts; n++ {
		if ((n-1)%30 >= 15) != super || u.ports[n] != nil {
			continue
		}
		port := &standinPort{USBPort: api.USBPort{Port: n, State: api.USBAttaching, ID: p.ID, Speed: p.Speed,
			Vendor: p.Vendor, Product: p.Product, Name: p.Name, Machine: p.Machine}, devid: p.DevID, attached: make(chan error, 1)}
		u.ports[n] = port
		return port, nil
	}
	return nil, fmt.Errorf("every port of the guest's of that speed is in use")
}

func (u *usbState) drop(port *standinPort) {
	u.mu.Lock()
	if u.ports[port.Port] == port {
		delete(u.ports, port.Port)
	}
	u.mu.Unlock()
}

func (u *usbState) list() api.USBList {
	u.mu.Lock()
	defer u.mu.Unlock()
	l := api.USBList{Ports: []api.USBPort{}}
	for _, p := range u.ports {
		l.Ports = append(l.Ports, p.USBPort)
	}
	sort.Slice(l.Ports, func(i, j int) bool { return l.Ports[i].Port < l.Ports[j].Port })
	return l
}

func (a *Agent) usbNotify() {
	l := a.usbTable().list()
	a.mu.Lock()
	host := a.host
	a.mu.Unlock()
	if host != nil {
		host.Notify(api.NotifyUSBChanged, l)
	}
}

func (a *Agent) attachUSBStream(token string, conn net.Conn) bool {
	u := a.usbTable()
	u.mu.Lock()
	port := u.tokens[token]
	delete(u.tokens, token)
	u.mu.Unlock()
	if port == nil {
		return false
	}
	if err := relay.WriteOK(conn); err != nil {
		port.attached <- err
		return true
	}
	busid, err := enumerate(conn, port)
	if err != nil {
		port.attached <- fmt.Errorf("the device did not enumerate: %w", err)
		return true
	}
	u.mu.Lock()
	port.conn = conn
	port.State, port.BusID = api.USBAttached, busid
	u.mu.Unlock()
	port.attached <- nil
	buf := make([]byte, 4096)
	for {
		if _, err := conn.Read(buf); err != nil {
			break
		}
	}
	u.drop(port)
	a.usbNotify()
	return true
}

func enumerate(conn net.Conn, port *standinPort) (string, error) {
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	defer conn.SetDeadline(time.Time{})
	seq := uint32(0)
	get := func(dtype uint8, length uint16) ([]byte, error) {
		seq++
		setup := [8]byte{0x80, 6, 0, dtype}
		binary.LittleEndian.PutUint16(setup[6:], length)
		b := usbip.AppendSubmit(nil, &usbip.Submit{Seq: seq, DevID: port.devid, Dir: usbip.DirIn, Length: uint32(length), NumPackets: -1, Setup: setup})
		if _, err := conn.Write(b); err != nil {
			return nil, err
		}
		_, rep, err := usbip.ReadReply(conn, func(uint32) (bool, int32) { return true, 0 })
		if err != nil {
			return nil, err
		}
		if rep.Status != 0 {
			return nil, fmt.Errorf("descriptor %d: status %d", dtype, rep.Status)
		}
		return rep.Data, nil
	}
	dev, err := get(1, 18)
	if err != nil {
		return "", err
	}
	if len(dev) < 18 || dev[1] != 1 {
		return "", fmt.Errorf("a device descriptor of %d bytes", len(dev))
	}
	if v, p := binary.LittleEndian.Uint16(dev[8:]), binary.LittleEndian.Uint16(dev[10:]); v != port.Vendor || p != port.Product {
		return "", fmt.Errorf("the device is %04x:%04x, not the %04x:%04x asked for", v, p, port.Vendor, port.Product)
	}
	head, err := get(2, 9)
	if err != nil || len(head) < 9 {
		return "", fmt.Errorf("the configuration's header: %v", err)
	}
	cfg, err := get(2, binary.LittleEndian.Uint16(head[2:]))
	if err != nil {
		return "", err
	}
	bus := 3
	if port.Speed == api.USBSpeedSuper {
		bus = 4
	}
	busid := fmt.Sprintf("%d-%d", bus, (port.Port-1)%15+1)
	port.Bus, port.Dev = bus, 2
	port.Nodes = []string{fmt.Sprintf("bus/usb/%03d/%03d", bus, 2)}
	port.Drivers = nil
	for i := 0; i+1 < len(cfg) && cfg[i] > 0; i += int(cfg[i]) {
		if cfg[i+1] != 4 || i+7 >= len(cfg) {
			continue
		}
		switch cfg[i+5] {
		case 2:
			port.Drivers = append(port.Drivers, "cdc_acm")
			port.Nodes = append(port.Nodes, "ttyACM0")
		case 10:
			port.Drivers = append(port.Drivers, "cdc_acm")
		case 8:
			port.Drivers = append(port.Drivers, "usb-storage")
			port.Nodes = append(port.Nodes, "sda")
		default:
			port.Drivers = append(port.Drivers, "")
		}
	}
	sort.Strings(port.Nodes)
	return busid, nil
}

func (a *Agent) SerialPorts() []string {
	u := a.usbTable()
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string{}, u.serial...)
}

func (a *Agent) Keys() []api.KeyInfo {
	u := a.usbTable()
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]api.KeyInfo{}, u.keys...)
}

func (a *Agent) OpenSerial(port string) (net.Conn, func(), error) {
	return a.openStream(api.StreamSerial, port)
}

func (a *Agent) KeyInit(id string, nonce []byte) ([]byte, error) {
	if len(nonce) != 8 {
		return nil, fmt.Errorf("a nonce is 8 bytes")
	}
	conn, done, err := a.openStream(api.StreamKey, id)
	if err != nil {
		return nil, err
	}
	defer done()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if typ, _, err := hidfwd.ReadFrame(conn); err != nil || typ != hidfwd.InfoFrame {
		return nil, fmt.Errorf("no Info first: %q %v", typ, err)
	}
	init := make([]byte, 64)
	binary.BigEndian.PutUint32(init, 0xffffffff)
	init[4], init[6] = 0x86, 8
	copy(init[7:], nonce)
	if err := hidfwd.WriteFrame(conn, hidfwd.Report, init); err != nil {
		return nil, err
	}
	for {
		typ, p, err := hidfwd.ReadFrame(conn)
		if err != nil {
			return nil, err
		}
		if typ == hidfwd.ClosedFrame {
			return nil, fmt.Errorf("the Mac's key went away")
		}
		if typ == hidfwd.Report && len(p) >= 19 && p[4] == 0x86 {
			return p[7:19], nil
		}
	}
}

func (a *Agent) openStream(service, port string) (net.Conn, func(), error) {
	var raw [relay.TokenLen / 2]byte
	rand.Read(raw[:])
	token := hex.EncodeToString(raw[:])
	answer := make(chan streamAnswer, 1)
	a.mu.Lock()
	host := a.host
	if host != nil {
		a.streams[token] = answer
	}
	a.mu.Unlock()
	if host == nil {
		return nil, nil, fmt.Errorf("there is no connection to the host")
	}
	if err := host.Notify(api.NotifyStreamRequest, api.StreamRequest{Token: token, Service: service, Port: port}); err != nil {
		return nil, nil, err
	}
	select {
	case got := <-answer:
		if got.conn == nil {
			return nil, nil, fmt.Errorf("refused: %s", got.refused)
		}
		return got.conn, func() { got.conn.Close(); close(got.done) }, nil
	case <-time.After(10 * time.Second):
		a.mu.Lock()
		delete(a.streams, token)
		a.mu.Unlock()
		return nil, nil, fmt.Errorf("the host did not answer")
	}
}

func (a *Agent) SerialEcho(port string, payload []byte) ([]byte, error) {
	conn, done, err := a.OpenSerial(port)
	if err != nil {
		return nil, err
	}
	defer done()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	raw := serialfwd.Termios2{Cflag: serialfwd.LCS8 | serialfwd.LCREAD | serialfwd.LCLOCAL, Ispeed: 115200, Ospeed: 115200}
	if err := serialfwd.WriteFrame(conn, serialfwd.Termios, append(raw.Marshal(), 0)); err != nil {
		return nil, err
	}
	if typ, p, err := serialfwd.ReadFrame(conn); err != nil || typ != serialfwd.Termios {
		return nil, fmt.Errorf("the termios' answer: %q %x %v", typ, p, err)
	}
	if err := serialfwd.WriteFrame(conn, serialfwd.Data, payload); err != nil {
		return nil, err
	}
	var back []byte
	for len(back) < len(payload) {
		typ, p, err := serialfwd.ReadFrame(conn)
		if err != nil {
			return back, err
		}
		switch typ {
		case serialfwd.Data:
			back = append(back, p...)
		case serialfwd.Closed:
			return back, fmt.Errorf("the Mac's port went away")
		}
	}
	return back, nil
}
