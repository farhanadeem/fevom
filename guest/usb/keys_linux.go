package usb

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"fev/guest/internal/hidfwd"
	api "fev/proto/agent"
	wire "fev/proto/hidfwd"
)

const keyMode = 0o666

func keyPhys(id string) string { return "fev-key:" + id }

type keyDev struct {
	info api.KeyInfo
	dev  *hidfwd.Device
}

func (m *Manager) SetKeys(keys []api.KeyInfo) ([]api.KeyNode, error) {
	want := map[string]api.KeyInfo{}
	for _, k := range keys {
		if err := api.CheckKey(k); err != nil {
			return nil, err
		}
		want[k.ID] = k
	}
	if len(keys) > 0 && m.o.KeyDial == nil {
		return nil, fmt.Errorf("this guest cannot forward security keys")
	}
	m.mu.Lock()
	if m.keys == nil {
		m.keys = map[string]*keyDev{}
	}
	var gone []*keyDev
	var added []api.KeyInfo
	for id, k := range m.keys {
		if w, ok := want[id]; !ok || !sameKey(w, k.info) {
			gone = append(gone, k)
			delete(m.keys, id)
		}
	}
	for id, k := range want {
		if m.keys[id] == nil {
			added = append(added, k)
		}
	}
	m.mu.Unlock()
	for _, k := range gone {
		k.dev.Close()
	}
	open := m.o.Uhid
	if open == nil {
		open = func() (io.ReadWriteCloser, error) { return os.OpenFile("/dev/uhid", os.O_RDWR, 0) }
	}
	var errs []string
	for _, k := range added {
		u, err := open()
		var dev *hidfwd.Device
		if err == nil {
			info := wire.Info{Name: k.Name, Vendor: k.Vendor, Product: k.Product, Version: k.Version, Serial: k.Serial, Descriptor: k.Descriptor}
			dev, err = hidfwd.New(u, info, keyPhys(k.ID), m.o.KeyDial(k.ID), m.o.Logf)
			if err != nil {
				u.Close()
			}
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", k.ID, err))
			continue
		}
		m.mu.Lock()
		m.keys[k.ID] = &keyDev{info: k, dev: dev}
		m.mu.Unlock()
		m.ownKey(k.ID)
	}
	m.Mirror()
	if len(errs) > 0 {
		return m.Keys(), fmt.Errorf("security keys not made: %s", strings.Join(errs, "; "))
	}
	return m.Keys(), nil
}

func sameKey(a, b api.KeyInfo) bool {
	return a.Name == b.Name && a.Vendor == b.Vendor && a.Product == b.Product && a.Version == b.Version &&
		a.Serial == b.Serial && string(a.Descriptor) == string(b.Descriptor)
}

func (m *Manager) Keys() []api.KeyNode {
	m.mu.Lock()
	var ids []string
	for id := range m.keys {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	sort.Strings(ids)
	out := []api.KeyNode{}
	for _, id := range ids {
		n, _ := m.keyNode(id)
		out = append(out, api.KeyNode{ID: id, Node: n.Name})
	}
	return out
}

func (m *Manager) keyNode(id string) (Node, bool) {
	devs, _ := filepath.Glob(filepath.Join(m.o.Sys, "bus/hid/devices/*/uevent"))
	for _, ue := range devs {
		b, err := os.ReadFile(ue)
		if err != nil || parseUevent(string(b))["HID_PHYS"] != keyPhys(id) {
			continue
		}
		raws, _ := filepath.Glob(filepath.Join(filepath.Dir(ue), "hidraw/hidraw*/dev"))
		for _, r := range raws {
			b, err := os.ReadFile(r)
			if err != nil {
				continue
			}
			maj, min, ok := strings.Cut(strings.TrimSpace(string(b)), ":")
			a, err1 := strconv.ParseUint(maj, 10, 32)
			c, err2 := strconv.ParseUint(min, 10, 32)
			if ok && err1 == nil && err2 == nil {
				return Node{Name: filepath.Base(filepath.Dir(r)), Major: uint32(a), Minor: uint32(c), Mode: keyMode}, true
			}
		}
	}
	return Node{}, false
}

func (m *Manager) keyNodes() []Node {
	var out []Node
	for _, k := range m.Keys() {
		if n, ok := m.keyNode(k.ID); ok {
			out = append(out, n)
		}
	}
	return out
}

func (m *Manager) ownKey(id string) {
	for i := 0; i < 50; i++ {
		if n, ok := m.keyNode(id); ok {
			p := filepath.Join(m.devDir(), n.Name)
			if _, err := os.Lstat(p); err == nil {
				unix.Chmod(p, keyMode)
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	m.o.Logf("usb: the security key %s has no node in /dev", id)
}
