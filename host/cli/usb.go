package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	api "fev/proto/daemon"
)

func (a *app) usbCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "usb",
		Short: "Manage USB passthrough",
		Long: `Give USB devices plugged into your Mac to Linux, and take them back.

Serial adapters and security keys are forwarded: Linux uses them while
macOS keeps them. Any other device is attached for dedicated passthrough:
macOS cannot use it until it is detached. Attached devices are in every
machine that is not isolated and can be given to containers with docker
run --device; -m gives one to a single machine.`,
		Args: args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "List USB devices",
		Long: `List the USB devices plugged into your Mac, each with how Linux has it:
forwarded, attached (and to which port and machine) or not shared.`,
		Args: args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.withDaemon(cmd.Context(), false, func(c *api.Client) error {
				l, err := c.USBList(cmd.Context())
				if err != nil {
					return err
				}
				return a.emit(usbRefList(l), func(w io.Writer) { usbListText(w, l) })
			})
		},
	}
	a.formatFlag(list)
	info := &cobra.Command{
		Use:   "info ID",
		Short: "Show USB device details",
		Long: `Show a USB device's details. ID is the device's ID as usb list shows it, or
its vendor and product in hex (1209:0001) when no other device has them.`,
		Args: args(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, argv []string) error {
			return a.withDaemon(cmd.Context(), false, func(c *api.Client) error {
				d, err := c.USBInfo(cmd.Context(), argv[0])
				if err != nil {
					return err
				}
				return a.emit(usbRefDevice(*d), func(w io.Writer) { usbInfoText(w, d) })
			})
		},
	}
	a.formatFlag(info)
	var machine string
	var remember, yes bool
	attach := &cobra.Command{
		Use:   "attach ID",
		Short: "Attach a USB device to Linux",
		Long: `Take a USB device from macOS and give it to Linux. It starts fev if it is
stopped, and returns once Linux has the device's drivers bound.

The first time a device is attached macOS asks you, in a dialog of its own,
whether to give it to Linux (every time for a keyboard, a mouse or a drive).
Taking devices from macOS needs Fevom's admin helper: sudo fev setup --admin.

-m gives the device to one machine alone; without it every machine that is
not isolated has it. Isolated machines never do. A forwarded device (a serial
adapter, a security key) is asked about first; -y takes it without asking.
--remember attaches the device again whenever it is plugged in.`,
		Args: args(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, argv []string) error {
			return a.withDaemon(cmd.Context(), false, func(c *api.Client) error {
				p := api.USBAttachParams{ID: argv[0], Machine: machine, Remember: remember, Confirm: yes}
				if !yes {
					d, err := c.USBInfo(cmd.Context(), argv[0])
					if err != nil {
						return err
					}
					if d.State == api.USBForwarded {
						ok, err := a.confirm(usbName(d)+" is forwarded: Linux already uses it while macOS keeps it. Take it from macOS?", "-y")
						if err != nil {
							return err
						}
						if !ok {
							return failf(ExitFailed, "not attached")
						}
						p.Confirm = true
					}
				}
				d, err := c.USBAttach(cmd.Context(), p)
				if err != nil {
					return err
				}
				return a.emit(usbRefDevice(*d), func(w io.Writer) { usbAttachedText(w, d) })
			})
		},
	}
	attach.Flags().StringVarP(&machine, "machine", "m", "", "target machine for USB passthrough")
	attach.Flags().BoolVar(&remember, "remember", false, "attach it again whenever it is plugged in")
	attach.Flags().BoolVarP(&yes, "yes", "y", false, "take a forwarded device without asking")
	var forget bool
	detach := &cobra.Command{
		Use:   "detach ID",
		Short: "Detach a USB device from Linux",
		Long: `Give a USB device back to macOS. ID is the device's ID, or the number of
the port usb list shows it on. --forget stops attaching it again when it
is plugged in.`,
		Args: args(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, argv []string) error {
			return a.withDaemon(cmd.Context(), false, func(c *api.Client) error {
				if err := c.USBDetach(cmd.Context(), api.USBDetachParams{ID: argv[0], Forget: forget}); err != nil {
					return err
				}
				if !a.quiet && !a.json() {
					fmt.Fprintln(a.Stdout, "Detached USB device")
				}
				if a.json() {
					return a.printJSON(api.Empty{})
				}
				return nil
			})
		},
	}
	detach.Flags().BoolVar(&forget, "forget", false, "stop attaching it when it is plugged in")
	cmd.AddCommand(list, info, attach, detach)
	return cmd
}

func (a *app) serialCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "serial",
		Short: "Manage serial devices",
		Args:  args(cobra.NoArgs),
		RunE:  func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "List serial devices",
		Long: `List your Mac's serial ports under both their names: the callout device
(/dev/cu.*) and the dial-in one (/dev/tty.*).`,
		Args: args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.withDaemon(cmd.Context(), false, func(c *api.Client) error {
				l, err := c.SerialList(cmd.Context())
				if err != nil {
					return err
				}
				return a.emit(l, func(w io.Writer) {
					rows := [][]string{}
					for _, p := range l.Devices {
						rows = append(rows, []string{p.Name, p.Kind, p.Path})
					}
					columns(w, rows)
				})
			})
		},
	}
	a.formatFlag(list)
	cmd.AddCommand(list)
	return cmd
}

func columns(w io.Writer, rows [][]string) {
	if len(rows) == 0 {
		return
	}
	n := 0
	for _, r := range rows {
		n = max(n, len(r))
	}
	width := make([]int, n)
	for _, r := range rows {
		for i, c := range r {
			width[i] = max(width[i], len(c))
		}
	}
	for _, r := range rows {
		var b strings.Builder
		for i, c := range r {
			if i == len(r)-1 {
				b.WriteString(c)
				break
			}
			fmt.Fprintf(&b, "%-*s  ", width[i], c)
		}
		fmt.Fprintln(w, b.String())
	}
}

func usbName(d *api.USBDevice) string {
	if d.ProductName != "" {
		return d.ProductName
	}
	return fmt.Sprintf("USB device %04x:%04x", d.Vendor, d.Product)
}

func usbState(d api.USBDevice) string {
	switch d.State {
	case api.USBAttached, api.USBAttaching:
		s := fmt.Sprintf("%s (port %d", d.State, d.Port)
		if d.Machine != "" {
			s += ", " + d.Machine
		}
		return s + ")"
	case api.USBNotShared:
		return "not shared"
	}
	return d.State
}

func usbListText(w io.Writer, l *api.USBList) {
	rows := [][]string{}
	for _, d := range l.Devices {
		name := strings.TrimSpace(d.VendorName + " " + usbName(&d))
		if d.BuiltIn {
			name += " (built in)"
		}
		row := []string{d.ID, fmt.Sprintf("%04x:%04x", d.Vendor, d.Product), name}
		if d.State != api.USBNotShared {
			row = append(row, usbState(d))
		}
		rows = append(rows, row)
	}
	columns(w, rows)
}

func usbInfoText(w io.Writer, d *api.USBDevice) {
	fmt.Fprintln(w, "Details:")
	kv(w, "ID", d.ID)
	if d.VendorName != "" {
		kv(w, "Manufacturer", d.VendorName)
	}
	kv(w, "Name", usbName(d))
	kv(w, "Type", usbType(*d))
	if d.BuiltIn {
		kv(w, "Built in", "yes: never given to Linux")
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Passthrough:")
	switch {
	case d.State != api.USBAttached && d.State != api.USBAttaching:
		kv(w, "Machine", "Not attached")
	case d.Machine != "":
		kv(w, "Machine", d.Machine)
	default:
		kv(w, "Machine", "All machines")
	}
	kv(w, "State", usbState(*d))
	if d.Port != 0 {
		kv(w, "Port", d.Port)
	}
	if d.BusID != "" {
		kv(w, "Linux bus ID", d.BusID)
	}
	if len(d.Drivers) > 0 {
		kv(w, "Drivers", strings.Join(d.Drivers, ", "))
	}
	for _, n := range d.Nodes {
		kv(w, "Node", "/dev/"+n)
	}
	for _, n := range d.Netdevs {
		kv(w, "Network interface", n)
	}
	if len(d.SerialPorts) > 0 {
		kv(w, "Serial ports", strings.Join(d.SerialPorts, ", "))
	}
	if d.Remembered {
		kv(w, "Remembered", "yes: attached whenever it is plugged in")
	}
	if d.Error != "" {
		kv(w, "Last error", d.Error)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Info:")
	kv(w, "Vendor/Product ID", fmt.Sprintf("%04x:%04x", d.Vendor, d.Product))
	if d.Serial != "" {
		kv(w, "Serial", d.Serial)
	}
	if c := usbMainClass(*d); c != 0 {
		name := usbClassName(c)
		kv(w, "Class", strings.ToUpper(name[:1])+name[1:])
	}
	kv(w, "Speed", usbSpeedText(d.Speed))
	if d.Bus != 0 || d.Address != 0 {
		kv(w, "Location", fmt.Sprintf("Bus %d, Device %d", d.Bus, d.Address))
	}
}

func usbMainClass(d api.USBDevice) uint8 {
	if d.Class == 0 && len(d.Interfaces) > 0 {
		return d.Interfaces[0].Class
	}
	return d.Class
}

func usbType(d api.USBDevice) string {
	switch {
	case d.FIDO:
		return "Security key"
	case len(d.SerialPorts) > 0:
		return "Serial"
	}
	switch usbMainClass(d) {
	case 8:
		return "Storage"
	case 1:
		return "Audio"
	case 3:
		return "Input"
	case 14:
		return "Video"
	case 2, 10, 0xe0:
		return "Network"
	}
	return "Other"
}

func usbSpeedText(s string) string {
	if t, ok := map[string]string{
		"low": "USB 1.0 (1.5 Mbps)", "full": "USB 1.1 (12 Mbps)", "high": "USB 2.0 (480 Mbps)",
		"super": "USB 3.0 (5 Gbps)", "super-plus": "USB 3.1 (10 Gbps)", "super-plus-x2": "USB 3.2 (20 Gbps)",
	}[s]; ok {
		return t
	}
	return s
}

type usbRef struct {
	BusID             string        `json:"bus_id"`
	Path              string        `json:"path"`
	Manufacturer      string        `json:"manufacturer"`
	SerialNumber      string        `json:"serial_number"`
	BusNum            int           `json:"bus_num"`
	DevNum            int           `json:"dev_num"`
	Speed             int           `json:"speed"`
	VendorID          uint16        `json:"vendor_id"`
	ProductID         uint16        `json:"product_id"`
	BCDDevice         uint16        `json:"bcd_device"`
	Class             uint8         `json:"class"`
	SubClass          uint8         `json:"sub_class"`
	Protocol          uint8         `json:"protocol"`
	Configuration     int           `json:"configuration"`
	NumConfigurations int           `json:"num_configurations"`
	Interfaces        []usbRefIface `json:"interfaces"`
	Category          string        `json:"category"`

	State       string   `json:"state"`
	Port        int      `json:"port,omitempty"`
	Machine     string   `json:"machine,omitempty"`
	LinuxBusID  string   `json:"linux_bus_id,omitempty"`
	Drivers     []string `json:"drivers,omitempty"`
	Nodes       []string `json:"nodes,omitempty"`
	Netdevs     []string `json:"netdevs,omitempty"`
	SerialPorts []string `json:"serial_ports,omitempty"`
	FIDO        bool     `json:"fido,omitempty"`
	BuiltIn     bool     `json:"built_in,omitempty"`
	Remembered  bool     `json:"remembered,omitempty"`
	Error       string   `json:"error,omitempty"`
}

type usbRefIface struct {
	Class    uint8 `json:"class"`
	SubClass uint8 `json:"sub_class"`
	Protocol uint8 `json:"protocol"`
}

func usbRefList(l *api.USBList) any {
	devices := []usbRef{}
	for _, d := range l.Devices {
		devices = append(devices, usbRefDevice(d))
	}
	return struct {
		Devices []usbRef      `json:"devices"`
		Ports   []api.USBPort `json:"ports"`
	}{devices, l.Ports}
}

func usbRefDevice(d api.USBDevice) usbRef {
	r := usbRef{
		BusID: d.ID, Path: usbName(&d), Manufacturer: d.VendorName, SerialNumber: d.Serial,
		BusNum: d.Bus, DevNum: d.Address, Speed: map[string]int{"low": 1, "full": 2, "high": 3, "super": 5, "super-plus": 6, "super-plus-x2": 6}[d.Speed],
		VendorID: d.Vendor, ProductID: d.Product, BCDDevice: d.BCDDevice, Class: d.Class, SubClass: d.SubClass, Protocol: d.Protocol,
		NumConfigurations: d.Configurations, Interfaces: []usbRefIface{}, Category: usbCategory(d),
		State: d.State, Port: d.Port, Machine: d.Machine, LinuxBusID: d.BusID, Drivers: d.Drivers, Nodes: d.Nodes,
		Netdevs: d.Netdevs, SerialPorts: d.SerialPorts, FIDO: d.FIDO, BuiltIn: d.BuiltIn, Remembered: d.Remembered, Error: d.Error,
	}
	for _, i := range d.Interfaces {
		r.Interfaces = append(r.Interfaces, usbRefIface{Class: i.Class, SubClass: i.Subclass, Protocol: i.Protocol})
	}
	return r
}

func usbCategory(d api.USBDevice) string {
	switch {
	case d.FIDO:
		return "securityKey"
	case len(d.SerialPorts) > 0:
		return "serial"
	}
	if c, ok := map[uint8]string{
		1: "audio", 2: "communications", 3: "hid", 6: "image", 7: "printer", 8: "massStorage", 9: "hub",
		10: "cdcData", 11: "smartCard", 14: "video", 0xe0: "wireless", 0xfe: "applicationSpecific", 0xff: "vendorSpecific",
	}[usbMainClass(d)]; ok {
		return c
	}
	return "other"
}

func usbAttachedText(w io.Writer, d *api.USBDevice) {
	where := "every machine that is not isolated, and containers that ask for it"
	if d.Machine != "" {
		where = "the machine " + d.Machine
	}
	fmt.Fprintf(w, "Attached %s on port %d, for %s.\n", usbName(d), d.Port, where)
	var nodes []string
	for _, n := range d.Nodes {
		nodes = append(nodes, "/dev/"+n)
	}
	if len(nodes) > 0 {
		kv(w, "nodes", strings.Join(nodes, " "))
	}
	if len(d.Netdevs) > 0 {
		kv(w, "network", strings.Join(d.Netdevs, " "))
	}
}

func usbClassName(c uint8) string {
	names := map[uint8]string{
		1: "audio", 2: "communications", 3: "HID", 5: "physical", 6: "image", 7: "printer", 8: "mass storage",
		9: "hub", 10: "CDC data", 11: "smart card", 13: "content security", 14: "video", 15: "personal healthcare",
		16: "audio/video", 0xdc: "diagnostic", 0xe0: "wireless controller", 0xef: "miscellaneous",
		0xfe: "application specific", 0xff: "vendor specific",
	}
	if n, ok := names[c]; ok {
		return n
	}
	return fmt.Sprintf("class %#02x", c)
}
