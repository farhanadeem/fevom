package agent

import (
	"context"
	"fmt"
	"strings"
)

const (
	MethodUSBAttach  = "usb.attach"
	MethodUSBDetach  = "usb.detach"
	MethodUSBList    = "usb.list"
	MethodSerialSet  = "serial.set"
	MethodKeysSet    = "keys.set"
	NotifyUSBChanged = "usb.changed"
)

const (
	USBSpeedLow   = "low"
	USBSpeedFull  = "full"
	USBSpeedHigh  = "high"
	USBSpeedSuper = "super"
)

const USBPorts = 60

const (
	USBAttaching = "attaching"
	USBAttached  = "attached"
)

type USBAttachParams struct {
	ID      string `json:"id"`
	Speed   string `json:"speed"`
	Vendor  uint16 `json:"vendor"`
	Product uint16 `json:"product"`
	Name    string `json:"name,omitempty"`
	DevID   uint32 `json:"devid"`
	Machine string `json:"machine,omitempty"`
}

type USBPort struct {
	Port    int      `json:"port"`
	State   string   `json:"state"`
	ID      string   `json:"id"`
	Speed   string   `json:"speed"`
	Vendor  uint16   `json:"vendor"`
	Product uint16   `json:"product"`
	Name    string   `json:"name,omitempty"`
	Machine string   `json:"machine,omitempty"`
	BusID   string   `json:"busid,omitempty"`
	Bus     int      `json:"bus,omitempty"`
	Dev     int      `json:"dev,omitempty"`
	Drivers []string `json:"drivers,omitempty"`
	Nodes   []string `json:"nodes,omitempty"`
	Netdevs []string `json:"netdevs,omitempty"`
}

type USBList struct {
	Ports []USBPort `json:"ports"`
}

type USBDetachParams struct {
	Port int `json:"port"`
}

const MaxSerialPorts = 64

type SerialSetParams struct {
	Ports []string `json:"ports"`
}

type SerialSet struct {
	Ports []string `json:"ports"`
}

const MaxKeys = 16

type KeyInfo struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Vendor     uint32 `json:"vendor"`
	Product    uint32 `json:"product"`
	Version    uint32 `json:"version"`
	Serial     string `json:"serial,omitempty"`
	Descriptor []byte `json:"descriptor"`
}

type KeysSetParams struct {
	Keys []KeyInfo `json:"keys"`
}

type KeysSet struct {
	Keys []KeyNode `json:"keys"`
}

type KeyNode struct {
	ID   string `json:"id"`
	Node string `json:"node,omitempty"`
}

func CheckKey(k KeyInfo) error {
	if k.ID == "" || len(k.ID) > 64 {
		return fmt.Errorf("key %q: an ID of 1 to 64 characters is needed", k.ID)
	}
	for _, c := range k.ID {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.') {
			return fmt.Errorf("key %q: %q is not a lower-case letter, digit, '-' or '.'", k.ID, c)
		}
	}
	if len(k.Descriptor) == 0 || len(k.Descriptor) > 4096 {
		return fmt.Errorf("key %s: a report descriptor of 1 to 4096 bytes is needed", k.ID)
	}
	if len(k.Name) > 127 || len(k.Serial) > 63 || strings.ContainsRune(k.Name+k.Serial, 0) {
		return fmt.Errorf("key %s: a name of at most 127 bytes and a serial of at most 63, without NUL", k.ID)
	}
	return nil
}

func CheckSerialPort(name string) error {
	rest, ok := strings.CutPrefix(name, "cu.")
	if !ok {
		rest, ok = strings.CutPrefix(name, "tty.")
	}
	if !ok || rest == "" || len(name) > 64 || rest == "." || rest == ".." {
		return fmt.Errorf("serial port %q: not cu.NAME or tty.NAME of at most 64 characters", name)
	}
	for _, c := range rest {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return fmt.Errorf("serial port %q: %q is not a letter, digit, '.', '_' or '-'", name, c)
		}
	}
	return nil
}

func CheckUSBAttach(p USBAttachParams) error {
	switch p.Speed {
	case USBSpeedLow, USBSpeedFull, USBSpeedHigh, USBSpeedSuper:
	default:
		return fmt.Errorf("usb.attach: unknown speed %q", p.Speed)
	}
	if p.ID == "" || len(p.ID) > 64 || strings.ContainsAny(p.ID, " \n") {
		return fmt.Errorf("usb.attach: a device ID of 1 to 64 characters with no space is needed")
	}
	if len(p.Name) > 256 {
		return fmt.Errorf("usb.attach: a name of at most 256 bytes")
	}
	if p.Machine != "" {
		if err := CheckMachineName(p.Machine); err != nil {
			return err
		}
	}
	return nil
}

func CheckUSBList(l USBList) error {
	if l.Ports == nil {
		return fmt.Errorf("usb: ports is null")
	}
	last := 0
	for _, p := range l.Ports {
		if p.Port < 1 || p.Port > USBPorts || p.Port <= last {
			return fmt.Errorf("usb: port %d out of range or order", p.Port)
		}
		last = p.Port
		if p.State != USBAttaching && p.State != USBAttached {
			return fmt.Errorf("usb: port %d: unknown state %q", p.Port, p.State)
		}
		if p.BusID == "" && (p.Bus != 0 || p.Dev != 0 || len(p.Nodes) > 0) {
			return fmt.Errorf("usb: port %d: numbers or nodes with no bus ID", p.Port)
		}
	}
	return nil
}

func (c *Client) USBAttach(ctx context.Context, p USBAttachParams, progress func(OperationProgress)) (*Operation, error) {
	return c.startOperation(ctx, MethodUSBAttach, p, progress)
}

func (c *Client) USBDetach(ctx context.Context, port int) error {
	return c.conn.Call(ctx, MethodUSBDetach, USBDetachParams{Port: port}, nil)
}

func (c *Client) USBList(ctx context.Context) (*USBList, error) {
	var r USBList
	return &r, c.conn.Call(ctx, MethodUSBList, Empty{}, &r)
}

func (c *Client) SerialSet(ctx context.Context, ports []string) (*SerialSet, error) {
	if ports == nil {
		ports = []string{}
	}
	var r SerialSet
	return &r, c.conn.Call(ctx, MethodSerialSet, SerialSetParams{Ports: ports}, &r)
}

func (c *Client) KeysSet(ctx context.Context, keys []KeyInfo) (*KeysSet, error) {
	if keys == nil {
		keys = []KeyInfo{}
	}
	var r KeysSet
	return &r, c.conn.Call(ctx, MethodKeysSet, KeysSetParams{Keys: keys}, &r)
}

func (c *Client) OnKeyStreamRequest(deliver func(StreamRequest)) {
	c.mu.Lock()
	c.keyStreams = deliver
	c.mu.Unlock()
}

func (c *Client) OnSerialStreamRequest(deliver func(StreamRequest)) {
	c.mu.Lock()
	c.serialStreams = deliver
	c.mu.Unlock()
}

func (c *Client) OnUSBChanged(deliver func(USBList)) {
	c.mu.Lock()
	c.usbChanged = deliver
	c.mu.Unlock()
}
