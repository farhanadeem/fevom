package daemon

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

const (
	MethodUSBList    = "usb.list"
	MethodUSBInfo    = "usb.info"
	MethodUSBAttach  = "usb.attach"
	MethodUSBDetach  = "usb.detach"
	MethodSerialList = "serial.list"
	NotifyUSBChanged = "usb.changed"
)

const KeyUSBRemembered = "usb.remembered"

const KeySerialForward = "serial.forward"

const KeyKeysForward = "keys.forward"

type USBRemembered struct {
	Vendor, Product uint16
	Serial          string
	ID              string
	Machine         string
}

func (r USBRemembered) String() string {
	s := fmt.Sprintf("%04x:%04x", r.Vendor, r.Product)
	if r.Serial != "" {
		s += ":" + r.Serial
	} else {
		s += "@" + r.ID
	}
	if r.Machine != "" {
		s += "=" + r.Machine
	}
	return s
}

func ParseUSBRemembered(s string) (USBRemembered, error) {
	var r USBRemembered
	rest := strings.TrimSpace(s)
	if at := strings.LastIndexByte(rest, '='); at >= 0 {
		r.Machine, rest = rest[at+1:], rest[:at]
		if r.Machine == "" {
			return r, fmt.Errorf("%q: nothing after =", s)
		}
	}
	if len(rest) < 10 || rest[4] != ':' || (rest[9] != ':' && rest[9] != '@') {
		return r, fmt.Errorf("%q is not VENDOR:PRODUCT:SERIAL or VENDOR:PRODUCT@ID", s)
	}
	v, err1 := strconv.ParseUint(rest[:4], 16, 16)
	p, err2 := strconv.ParseUint(rest[5:9], 16, 16)
	if err1 != nil || err2 != nil {
		return r, fmt.Errorf("%q: the vendor and product are four hex digits each", s)
	}
	r.Vendor, r.Product = uint16(v), uint16(p)
	if rest[9] == ':' {
		r.Serial = rest[10:]
	} else {
		r.ID = rest[10:]
	}
	if r.Serial == "" && r.ID == "" {
		return r, fmt.Errorf("%q: no serial or ID", s)
	}
	if strings.ContainsAny(r.Serial+r.ID, "\n\x00") {
		return r, fmt.Errorf("%q: a newline or NUL", s)
	}
	return r, nil
}

func (r USBRemembered) Matches(d USBDevice) bool {
	if d.Vendor != r.Vendor || d.Product != r.Product {
		return false
	}
	if r.Serial != "" {
		return d.Serial == r.Serial
	}
	return d.Serial == "" && d.ID == r.ID
}

func RememberedOf(d USBDevice, machine string) USBRemembered {
	r := USBRemembered{Vendor: d.Vendor, Product: d.Product, Serial: d.Serial, Machine: machine}
	if d.Serial == "" {
		r.ID = d.ID
	}
	return r
}

const (
	USBNotShared = "not_shared"
	USBForwarded = "forwarded"
	USBAttaching = "attaching"
	USBAttached  = "attached"
)

type USBInterface struct {
	Class    uint8 `json:"class"`
	Subclass uint8 `json:"subclass"`
	Protocol uint8 `json:"protocol"`
}

type USBDevice struct {
	ID             string         `json:"id"`
	Vendor         uint16         `json:"vendor"`
	Product        uint16         `json:"product"`
	VendorName     string         `json:"vendor_name,omitempty"`
	ProductName    string         `json:"product_name,omitempty"`
	Serial         string         `json:"serial,omitempty"`
	Speed          string         `json:"speed"`
	Class          uint8          `json:"class"`
	SubClass       uint8          `json:"subclass,omitempty"`
	Protocol       uint8          `json:"protocol,omitempty"`
	Bus            int            `json:"bus,omitempty"`
	Address        int            `json:"address,omitempty"`
	BCDDevice      uint16         `json:"bcd_device,omitempty"`
	Configurations int            `json:"configurations,omitempty"`
	Interfaces     []USBInterface `json:"interfaces"`
	State          string         `json:"state"`
	BuiltIn        bool           `json:"built_in,omitempty"`
	SerialPorts    []string       `json:"serial_ports,omitempty"`
	FIDO           bool           `json:"fido,omitempty"`
	Port           int            `json:"port,omitempty"`
	Machine        string         `json:"machine,omitempty"`
	BusID          string         `json:"busid,omitempty"`
	Drivers        []string       `json:"drivers,omitempty"`
	Nodes          []string       `json:"nodes,omitempty"`
	Netdevs        []string       `json:"netdevs,omitempty"`
	Remembered     bool           `json:"remembered,omitempty"`
	Error          string         `json:"error,omitempty"`
}

type USBPort struct {
	Port    int      `json:"port"`
	ID      string   `json:"id"`
	State   string   `json:"state"`
	Speed   string   `json:"speed"`
	Machine string   `json:"machine,omitempty"`
	BusID   string   `json:"busid,omitempty"`
	Nodes   []string `json:"nodes,omitempty"`
}

type USBList struct {
	Devices []USBDevice `json:"devices"`
	Ports   []USBPort   `json:"ports"`
}

type USBChanged struct {
	Subscription uint64 `json:"subscription"`
	USBList
}

type USBInfoParams struct {
	ID string `json:"id"`
}

type USBAttachParams struct {
	ID       string `json:"id"`
	Machine  string `json:"machine,omitempty"`
	Remember bool   `json:"remember,omitempty"`
	Confirm  bool   `json:"confirm,omitempty"`
}

type USBDetachParams struct {
	ID     string `json:"id"`
	Forget bool   `json:"forget,omitempty"`
}

type SerialPort struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Kind string `json:"kind"`
}

type SerialList struct {
	Devices []SerialPort `json:"devices"`
}

func USBPortNumber(id string) (int, bool) {
	n, err := strconv.Atoi(id)
	return n, err == nil && n > 0 && strconv.Itoa(n) == id && len(id) < 8
}

func CheckUSBList(l USBList) error {
	if l.Devices == nil || l.Ports == nil {
		return fmt.Errorf("usb: devices or ports is null")
	}
	if !sort.SliceIsSorted(l.Devices, func(i, j int) bool { return l.Devices[i].ID < l.Devices[j].ID }) {
		return fmt.Errorf("usb: devices out of order")
	}
	byID := map[string]USBDevice{}
	for _, d := range l.Devices {
		if err := CheckUSBDevice(d); err != nil {
			return err
		}
		byID[d.ID] = d
	}
	last := 0
	for _, p := range l.Ports {
		if p.Port <= last {
			return fmt.Errorf("usb: port %d out of order", p.Port)
		}
		last = p.Port
		if p.State != USBAttaching && p.State != USBAttached {
			return fmt.Errorf("usb: port %d: state %q", p.Port, p.State)
		}
		if d, ok := byID[p.ID]; ok && d.Port != p.Port {
			return fmt.Errorf("usb: port %d holds %s, which says port %d", p.Port, p.ID, d.Port)
		}
	}
	return nil
}

func CheckUSBDevice(d USBDevice) error {
	if d.ID == "" || strings.ContainsAny(d.ID, " \n") {
		return fmt.Errorf("usb: device ID %q", d.ID)
	}
	if d.Interfaces == nil {
		return fmt.Errorf("usb: %s: interfaces is null", d.ID)
	}
	switch d.State {
	case USBNotShared, USBForwarded:
		if d.Port != 0 || d.BusID != "" || len(d.Nodes) > 0 {
			return fmt.Errorf("usb: %s: %s with a place in Linux", d.ID, d.State)
		}
	case USBAttaching:
	case USBAttached:
		if d.Port == 0 {
			return fmt.Errorf("usb: %s: %s with no port", d.ID, d.State)
		}
	default:
		return fmt.Errorf("usb: %s: unknown state %q", d.ID, d.State)
	}
	if d.State == USBForwarded && len(d.SerialPorts) == 0 && !d.FIDO {
		return fmt.Errorf("usb: %s: forwarded with neither ports nor a key", d.ID)
	}
	if d.BuiltIn && d.State != USBNotShared {
		return fmt.Errorf("usb: %s: a built-in device %s", d.ID, d.State)
	}
	return nil
}

func (c *Client) USBList(ctx context.Context) (*USBList, error) {
	var r USBList
	return &r, c.conn.Call(ctx, MethodUSBList, Empty{}, &r)
}

func (c *Client) USBInfo(ctx context.Context, id string) (*USBDevice, error) {
	var r USBDevice
	return &r, c.conn.Call(ctx, MethodUSBInfo, USBInfoParams{ID: id}, &r)
}

func (c *Client) USBAttach(ctx context.Context, p USBAttachParams) (*USBDevice, error) {
	var r USBDevice
	return &r, c.conn.Call(ctx, MethodUSBAttach, p, &r)
}

func (c *Client) USBDetach(ctx context.Context, p USBDetachParams) error {
	return c.conn.Call(ctx, MethodUSBDetach, p, nil)
}

func (c *Client) SerialList(ctx context.Context) (*SerialList, error) {
	var r SerialList
	return &r, c.conn.Call(ctx, MethodSerialList, Empty{}, &r)
}
