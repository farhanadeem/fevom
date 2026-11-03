package usb

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	api "fev/proto/agent"
)

const statusSample = `hub port sta spd dev      sockfd local_busid
hs  0000 006 003 00010001 000004 1-1
hs  0001 004 000 00000000 000000 0-0
hs  0002 004 000 00000000 000000 0-0
ss  0015 004 000 00000000 000000 0-0
ss  0016 006 005 00020003 000007 2-1
ss  0017 004 000 00000000 000000 0-0
`

func TestTheVhciStatusReadsIntoPorts(t *testing.T) {
	ports, err := parseStatus(statusSample)
	if err != nil {
		t.Fatal(err)
	}
	if len(ports) != 6 {
		t.Fatalf("%d ports", len(ports))
	}
	if p := ports[0]; p.Super || p.Port != 0 || p.Free() || p.Speed != 3 || p.DevID != 0x10001 || p.BusID != "1-1" {
		t.Errorf("port 0: %+v", p)
	}
	if p := ports[1]; !p.Free() || p.BusID != "" {
		t.Errorf("port 1: %+v", p)
	}
	if p := ports[4]; !p.Super || p.Port != 16 || p.BusID != "2-1" || p.DevID != 0x20003 {
		t.Errorf("port 16: %+v", p)
	}
	for _, bad := range []string{"hs 0000 006\n", "xx  0000 004 000 00000000 000000 0-0\n", "hs  zz 004 000 00000000 000000 0-0\n"} {
		if _, err := parseStatus(bad); err == nil {
			t.Errorf("%q read", bad)
		}
	}
}

func TestADeviceTakesTheLowestFreePortOfItsSpeed(t *testing.T) {
	ports, _ := parseStatus(statusSample)
	for _, c := range []struct {
		speed string
		taken map[int]bool
		want  int
		ok    bool
	}{
		{api.USBSpeedHigh, nil, 1, true},
		{api.USBSpeedFull, nil, 1, true},
		{api.USBSpeedLow, map[int]bool{1: true}, 2, true},
		{api.USBSpeedHigh, map[int]bool{1: true, 2: true}, 0, false},
		{api.USBSpeedSuper, nil, 15, true},
		{api.USBSpeedSuper, map[int]bool{15: true}, 17, true},
	} {
		p, ok := pickPort(ports, c.speed, c.taken)
		if ok != c.ok || (ok && p.Port != c.want) {
			t.Errorf("%s with %v taken: %+v %v, want %d %v", c.speed, c.taken, p, ok, c.want, c.ok)
		}
	}
	if got := attachLine(15, 9, 0x20003, api.USBSpeedSuper); got != "15 9 131075 5" {
		t.Errorf("attach line %q", got)
	}
	if got := attachLine(0, 4, 0x10001, api.USBSpeedHigh); got != "0 4 65537 3" {
		t.Errorf("attach line %q", got)
	}
}

func TestADevicesNodesAreReadFromItsSysfsTree(t *testing.T) {
	dir := t.TempDir()
	dev := filepath.Join(dir, "3-1")
	write := func(rel, content string) {
		p := filepath.Join(dev, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("uevent", "MAJOR=189\nMINOR=257\nDEVNAME=bus/usb/003/002\nDEVTYPE=usb_device\n")
	write("3-1:1.0/tty/ttyACM0/uevent", "MAJOR=166\nMINOR=0\nDEVNAME=ttyACM0\n")
	write("3-1:1.1/host0/target0:0:0/0:0:0:0/block/sda/uevent", "MAJOR=8\nMINOR=0\nDEVNAME=sda\nDEVTYPE=disk\n")
	write("3-1:1.1/host0/target0:0:0/0:0:0:0/block/sda/sda1/uevent", "MAJOR=8\nMINOR=1\nDEVNAME=sda1\nDEVTYPE=partition\n")
	write("3-1:1.1/host0/target0:0:0/0:0:0:0/scsi_generic/sg0/uevent", "MAJOR=21\nMINOR=0\nDEVNAME=sg0\n")
	write("3-1:1.2/net/usb0/uevent", "INTERFACE=usb0\nIFINDEX=7\n")
	write("3-1:1.3/evil/uevent", "MAJOR=1\nMINOR=3\nDEVNAME=../etc/passwd\n")
	write("3-1:1.3/evil2/uevent", "MAJOR=1\nMINOR=3\nDEVNAME=/etc/passwd\n")
	write("3-1:1.0/uevent", "DEVTYPE=usb_interface\nDRIVER=cdc_acm\n")
	nodes, netdevs := sysNodes(dev)
	want := []Node{
		{Name: "bus/usb/003/002", Major: 189, Minor: 257},
		{Name: "sda", Block: true, Major: 8},
		{Name: "sda1", Block: true, Major: 8, Minor: 1},
		{Name: "sg0", Major: 21},
		{Name: "ttyACM0", Major: 166},
	}
	if !reflect.DeepEqual(nodes, want) {
		t.Errorf("nodes %+v", nodes)
	}
	if !reflect.DeepEqual(netdevs, []string{"usb0"}) {
		t.Errorf("netdevs %v", netdevs)
	}
}

func TestAMachinesNodeGetsTheGroupAndModeUdevGives(t *testing.T) {
	for _, c := range []struct {
		n    Node
		want nodeRule
	}{
		{Node{Name: "bus/usb/003/002"}, nodeRule{"plugdev", 0o664}},
		{Node{Name: "ttyUSB0"}, nodeRule{"dialout", 0o660}},
		{Node{Name: "ttyACM1"}, nodeRule{"dialout", 0o660}},
		{Node{Name: "cu.usbserial-A5"}, nodeRule{"dialout", 0o660}},
		{Node{Name: "tty.usbserial-A5"}, nodeRule{"dialout", 0o660}},
		{Node{Name: "sdb1", Block: true}, nodeRule{"disk", 0o660}},
		{Node{Name: "sg0"}, nodeRule{"disk", 0o660}},
		{Node{Name: "video0"}, nodeRule{"video", 0o660}},
		{Node{Name: "snd/pcmC1D0p"}, nodeRule{"audio", 0o660}},
		{Node{Name: "usb/lp0"}, nodeRule{"lp", 0o660}},
		{Node{Name: "hidraw0"}, nodeRule{"", 0o600}},
		{Node{Name: "hidraw1", Mode: 0o666}, nodeRule{"", 0o666}},
		{Node{Name: "usbtmc0"}, nodeRule{"", 0o600}},
	} {
		if got := ruleFor(c.n); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.n.Name, got, c.want)
		}
	}
	group := filepath.Join(t.TempDir(), "group")
	os.WriteFile(group, []byte("root:x:0:\ndialout:x:20:u\ndisk:x:6:\n"), 0o644)
	if id, ok := groupID(group, "dialout"); !ok || id != 20 {
		t.Errorf("dialout: %d %v", id, ok)
	}
	if _, ok := groupID(group, "video"); ok {
		t.Error("a group the machine lacks was found")
	}
	if _, ok := groupID(group, ""); ok {
		t.Error("no group was found")
	}
}
