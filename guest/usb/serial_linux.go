package usb

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"fev/guest/internal/cuse"
	"fev/guest/internal/serialfwd"
	api "fev/proto/agent"
)

const dialoutGID = 20

type serialPort struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (m *Manager) SetSerial(names []string) ([]string, error) {
	for _, n := range names {
		if err := api.CheckSerialPort(n); err != nil {
			return nil, err
		}
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	m.mu.Lock()
	if m.serial == nil {
		m.serial = map[string]*serialPort{}
	}
	var gone []*serialPort
	for n, p := range m.serial {
		if !want[n] {
			gone = append(gone, p)
			delete(m.serial, n)
		}
	}
	var added []string
	for n := range want {
		if m.serial[n] != nil {
			continue
		}
		if m.o.SerialDial == nil {
			m.mu.Unlock()
			return nil, fmt.Errorf("this guest cannot forward serial ports")
		}
		ctx, cancel := context.WithCancel(context.Background())
		p := &serialPort{cancel: cancel, done: make(chan struct{})}
		m.serial[n] = p
		added = append(added, n)
		dev := serialfwd.NewPort(m.o.SerialDial(n))
		serve := m.o.ServeCUSE
		if serve == nil {
			serve = func(ctx context.Context, name string, dev cuse.Device) error { return cuse.Serve(ctx, name, dev) }
		}
		go func(name string) {
			defer close(p.done)
			if err := serve(ctx, name, dev); err != nil && ctx.Err() == nil {
				m.o.Logf("usb: the serial port %s stopped: %v", name, err)
			}
		}(n)
	}
	m.mu.Unlock()
	for _, p := range gone {
		p.cancel()
		<-p.done
	}
	for _, n := range added {
		m.ownSerial(n)
	}
	m.Mirror()
	return m.SerialPorts(), nil
}

func (m *Manager) SerialPorts() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []string{}
	for n := range m.serial {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (m *Manager) ownSerial(name string) {
	p := filepath.Join(m.devDir(), name)
	for i := 0; i < 50; i++ {
		if _, err := os.Lstat(p); err == nil {
			os.Lchown(p, 0, dialoutGID)
			unix.Chmod(p, 0o660)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	m.o.Logf("usb: the serial port %s has no node in /dev", name)
}

func (m *Manager) devDir() string {
	if m.o.Dev != "" {
		return m.o.Dev
	}
	return "/dev"
}

func (m *Manager) serialNodes() []Node {
	var out []Node
	for _, n := range m.SerialPorts() {
		b, err := os.ReadFile(filepath.Join(m.o.Sys, "class/cuse", n, "dev"))
		if err != nil {
			continue
		}
		maj, min, ok := strings.Cut(strings.TrimSpace(string(b)), ":")
		a, err1 := strconv.ParseUint(maj, 10, 32)
		b2, err2 := strconv.ParseUint(min, 10, 32)
		if !ok || err1 != nil || err2 != nil {
			continue
		}
		out = append(out, Node{Name: n, Major: uint32(a), Minor: uint32(b2)})
	}
	return out
}
