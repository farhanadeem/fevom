package main

import (
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"

	"fev/host/daemon"
	"fev/host/daemon/home"
	"fev/host/usb"
	"fev/proto/agent"
)

func usbModule(layout home.Layout, network *daemon.Network, machines *daemon.Machines) *daemon.USB {
	m := &daemon.USB{Serial: usb.SerialPorts, Keys: usb.Keys, OpenKey: usb.OpenKey, Isolated: machines.IsIsolated}
	m.Machine = machines.RunState
	if prev := machines.OnState; prev != nil {
		machines.OnState = func(st agent.MachineState) {
			prev(st)
			m.MachineState(st)
		}
	} else {
		machines.OnState = m.MachineState
	}
	if spec := os.Getenv("FEV_USB_GADGETS"); spec != "" {
		g, err := usb.NewGadgets(spec)
		if err != nil {
			log.Fatalf("FEV_USB_GADGETS: %v", err)
		}
		m.Source, m.Serial, m.Keys, m.OpenKey = g, g.SerialPorts, g.Keys, g.OpenKey
		m.Control = func() error {
			sock := filepath.Join(layout.RunDir(), "usb-gadgets.sock")
			os.Remove(sock)
			l, err := net.Listen("unix", sock)
			if err != nil {
				return fmt.Errorf("the USB gadgets' socket: %w", err)
			}
			go g.Serve(l)
			return nil
		}
		return m
	}
	if sock := os.Getenv("FEV_USB_HELPER"); sock != "" {
		m.Source = usb.Mac{Helper: func() usb.Helper { return daemon.SocketHelper{Path: sock} }}
		return m
	}
	m.Source = usb.Mac{Helper: func() usb.Helper {
		if network == nil || network.Helper == nil || !network.AdminEnabled() {
			return nil
		}
		return network.Helper
	}}
	return m
}
