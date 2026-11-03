package usb

import (
	"bufio"
	"fmt"
	"strconv"
	"strings"

	api "fev/proto/agent"
)

const (
	vdevNull        = 0x04
	vdevNotAssigned = 0x05
	vdevUsed        = 0x06
	vdevError       = 0x07
)

var speedNumber = map[string]int{api.USBSpeedLow: 1, api.USBSpeedFull: 2, api.USBSpeedHigh: 3, api.USBSpeedSuper: 5}

type vhciPort struct {
	Super bool
	Port  int
	State int
	Speed int
	DevID uint32
	BusID string
}

func (p vhciPort) Free() bool { return p.State == vdevNull }

func parseStatus(text string) ([]vhciPort, error) {
	var out []vhciPort
	sc := bufio.NewScanner(strings.NewReader(text))
	first := true
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 {
			continue
		}
		if first && f[0] == "hub" {
			first = false
			continue
		}
		first = false
		if len(f) < 7 || (f[0] != "hs" && f[0] != "ss") {
			return nil, fmt.Errorf("vhci status: a line %q", sc.Text())
		}
		port, err1 := strconv.Atoi(f[1])
		state, err2 := strconv.Atoi(f[2])
		speed, err3 := strconv.Atoi(f[3])
		devid, err4 := strconv.ParseUint(f[4], 16, 32)
		if err := firstErr(err1, err2, err3, err4); err != nil {
			return nil, fmt.Errorf("vhci status: a line %q: %v", sc.Text(), err)
		}
		p := vhciPort{Super: f[0] == "ss", Port: port, State: state, Speed: speed, DevID: uint32(devid)}
		if f[6] != "0-0" {
			p.BusID = f[6]
		}
		out = append(out, p)
	}
	return out, sc.Err()
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

func pickPort(ports []vhciPort, speed string, taken map[int]bool) (vhciPort, bool) {
	super := speed == api.USBSpeedSuper
	best, found := vhciPort{}, false
	for _, p := range ports {
		if p.Super != super || !p.Free() || taken[p.Port] {
			continue
		}
		if !found || p.Port < best.Port {
			best, found = p, true
		}
	}
	return best, found
}

func attachLine(port, fd int, devid uint32, speed string) string {
	return fmt.Sprintf("%d %d %d %d", port, fd, devid, speedNumber[speed])
}

func parseUevent(text string) map[string]string {
	out := map[string]string{}
	for _, l := range strings.Split(text, "\n") {
		if k, v, ok := strings.Cut(l, "="); ok {
			out[k] = v
		}
	}
	return out
}

func parseUeventMessage(msg string) map[string]string {
	out := map[string]string{}
	for i, part := range strings.Split(msg, "\x00") {
		if i == 0 {
			continue
		}
		if k, v, ok := strings.Cut(part, "="); ok {
			out[k] = v
		}
	}
	return out
}
