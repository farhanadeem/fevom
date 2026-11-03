package usb

import (
	"bytes"
	"testing"

	"fev/proto/agent"
)

func TestADeviceIsNamedByItsLocationID(t *testing.T) {
	for loc, want := range map[uint32]string{
		0x03200000: "03200000",
		0x02130000: "02130000",
		0x14100000: "14100000",
	} {
		if got := DeviceID(loc); got != want {
			t.Errorf("%#x is %s, want %s", loc, got, want)
		}
	}
}

func TestTheMacsSerialPortsAreListedUnderBothNames(t *testing.T) {
	ports := SerialPorts()
	kinds := map[string]bool{}
	for _, p := range ports {
		kinds[p.Kind] = true
		if p.Path != "/dev/"+p.Name {
			t.Errorf("%+v: the path is not /dev/NAME", p)
		}
	}
	if len(ports) > 0 && (!kinds["callout"] || !kinds["tty"]) {
		t.Errorf("one kind missing: %+v", ports)
	}
}

func TestTheMacsSecurityKeysAreListedWithTheirDescriptors(t *testing.T) {
	for _, k := range Keys() {
		info := agent.KeyInfo{ID: k.ID, Name: k.Info.Name, Serial: k.Info.Serial, Descriptor: k.Info.Descriptor}
		if err := agent.CheckKey(info); err != nil {
			t.Errorf("%+v: %v", k, err)
		}
		if !bytes.Contains(k.Info.Descriptor, []byte{0xd0, 0xf1}) {
			t.Errorf("%s: the descriptor has no FIDO usage page: % x", k.ID, k.Info.Descriptor)
		}
	}
}

func TestASpeedIsNamedByItsPropertysNumbering(t *testing.T) {
	for _, c := range []struct {
		prop string
		v    int64
		want string
	}{
		{"USBSpeed", 4, "super"}, {"USBSpeed", 5, "super-plus"}, {"USBSpeed", 6, "super-plus-x2"},
		{"USBSpeed", 3, "high"}, {"USBSpeed", 2, "low"}, {"USBSpeed", 1, "full"},
		{"Device Speed", 3, "super"}, {"Device Speed", 0, "low"}, {"Device Speed", 2, "high"},
	} {
		if got := speedName(c.prop, c.v); got != c.want {
			t.Errorf("%s %d: %q, want %q", c.prop, c.v, got, c.want)
		}
	}
}
