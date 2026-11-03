package usb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"fev/guest/internal/cuse"
	api "fev/proto/agent"
)

var (
	ErrNoMachine = errors.New("no such running machine")
	ErrIsolated  = errors.New("an isolated machine is given no devices")
)

type Machine struct {
	Name, Group string
	PID         int
	Isolated    bool
}

type DenyList interface {
	Set(nodes []Node) error
	Close() error
}

type Options struct {
	Sys                       string
	Machines                  func() []Machine
	Notify                    func(api.USBList)
	Logf                      func(format string, args ...any)
	Enumerate                 time.Duration
	Dev                       string
	SerialDial                func(name string) func(ctx context.Context) (net.Conn, error)
	ServeCUSE                 func(ctx context.Context, name string, dev cuse.Device) error
	KeyDial                   func(id string) func(ctx context.Context) (io.ReadWriteCloser, error)
	Uhid                      func() (io.ReadWriteCloser, error)
	MoveNetdev                func(name string, pid int) error
	FirmwareDir               func() (string, error)
	FirmwareURL, FirmwareLock string
	Proc                      string
	DenyList                  func(group string) (DenyList, error)
}

type Manager struct {
	o Options

	scan, mirror sync.Mutex

	mu          sync.Mutex
	ports       map[int]*port
	mirrored    map[string]map[string]Node
	denied      map[string]*denied
	listening   bool
	changed     chan struct{}
	kick        chan struct{}
	serial      map[string]*serialPort
	keys        map[string]*keyDev
	firmwareDir string
	fetch       sync.Mutex
}

type port struct {
	api.USBPort
	vhci   int
	nodes  []Node
	handed bool
	moved  map[string]bool
}

func NewManager(o Options) *Manager {
	if o.Sys == "" {
		o.Sys = "/sys"
	}
	if o.Enumerate == 0 {
		o.Enumerate = 10 * time.Second
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	return &Manager{o: o, ports: map[int]*port{}, mirrored: map[string]map[string]Node{}, denied: map[string]*denied{}, changed: make(chan struct{}), kick: make(chan struct{}, 1)}
}

func (m *Manager) vhciDir() string { return filepath.Join(m.o.Sys, "devices/platform/vhci_hcd.0") }

func (m *Manager) status() ([]vhciPort, error) {
	files, _ := filepath.Glob(filepath.Join(m.o.Sys, "devices/platform/vhci_hcd.*/status*"))
	if len(files) == 0 {
		return nil, errors.New("this kernel has no vhci-hcd: USB devices cannot be attached")
	}
	var out []vhciPort
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		ps, err := parseStatus(string(b))
		if err != nil {
			return nil, err
		}
		out = append(out, ps...)
	}
	return out, nil
}

type Reservation struct {
	m    *Manager
	p    *port
	done bool
}

func (m *Manager) Reserve(p api.USBAttachParams) (*Reservation, error) {
	if p.Machine != "" {
		found := false
		for _, mc := range m.o.Machines() {
			if mc.Name == p.Machine {
				if mc.Isolated {
					return nil, fmt.Errorf("%s: %w", p.Machine, ErrIsolated)
				}
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("%s: %w", p.Machine, ErrNoMachine)
		}
	}
	st, err := m.status()
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	taken := map[int]bool{}
	for n := range m.ports {
		taken[n] = true
	}
	vp, ok := pickPort(st, p.Speed, taken)
	if !ok {
		kind := "high-speed"
		if p.Speed == api.USBSpeedSuper {
			kind = "SuperSpeed"
		}
		return nil, fmt.Errorf("every %s port of the guest's is in use", kind)
	}
	pt := &port{vhci: vp.Port, USBPort: api.USBPort{
		Port: vp.Port + 1, State: api.USBAttaching, ID: p.ID, Speed: p.Speed,
		Vendor: p.Vendor, Product: p.Product, Name: p.Name, Machine: p.Machine,
	}}
	m.ports[vp.Port] = pt
	m.notifyLocked()
	return &Reservation{m: m, p: pt}, nil
}

func (r *Reservation) Release() {
	m := r.m
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.done {
		return
	}
	r.done = true
	if m.ports[r.p.vhci] == r.p {
		delete(m.ports, r.p.vhci)
		m.notifyLocked()
	}
}

func (r *Reservation) Attach(ctx context.Context, conn net.Conn, devid uint32) (api.USBPort, error) {
	m := r.m
	sc, ok := conn.(syscall.Conn)
	if !ok {
		r.Release()
		return api.USBPort{}, errors.New("the stream is not a socket")
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		r.Release()
		return api.USBPort{}, err
	}
	m.listen()
	var werr error
	err = raw.Control(func(fd uintptr) {
		line := attachLine(r.p.vhci, int(fd), devid, r.p.Speed)
		werr = os.WriteFile(filepath.Join(m.vhciDir(), "attach"), []byte(line), 0)
		if werr != nil {
			werr = fmt.Errorf("vhci-hcd refused %q: %w", line, werr)
		}
	})
	if err == nil {
		err = werr
	}
	if err != nil {
		r.Release()
		return api.USBPort{}, err
	}
	m.mu.Lock()
	r.p.handed = true
	m.mu.Unlock()
	m.o.Logf("usb: %s (%04x:%04x %s) on port %d", r.p.ID, r.p.Vendor, r.p.Product, r.p.Name, r.p.Port)
	deadline := time.NewTimer(m.o.Enumerate)
	defer deadline.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		m.rescan()
		m.mu.Lock()
		cur, still := m.ports[r.p.vhci]
		state := api.USBPort{}
		if still && cur == r.p {
			state = cur.USBPort
		}
		changed := m.changed
		m.mu.Unlock()
		switch {
		case !still || cur != r.p:
			r.done = true
			return api.USBPort{}, errors.New("the device went away while the guest enumerated it")
		case state.State == api.USBAttached:
			r.done = true
			return state, nil
		}
		select {
		case <-changed:
		case <-tick.C:
		case <-deadline.C:
			m.detachPort(r.p.vhci)
			r.Release()
			return api.USBPort{}, fmt.Errorf("the device did not enumerate within %v", m.o.Enumerate)
		case <-ctx.Done():
			m.detachPort(r.p.vhci)
			r.Release()
			return api.USBPort{}, ctx.Err()
		}
	}
}

func (m *Manager) Detach(apiPort int) error {
	if apiPort < 1 || apiPort > api.USBPorts {
		return fmt.Errorf("no port %d: the guest's ports are 1 to %d", apiPort, api.USBPorts)
	}
	err := m.detachPort(apiPort - 1)
	m.rescan()
	return err
}

func (m *Manager) detachPort(vhci int) error {
	st, err := m.status()
	if err != nil {
		return err
	}
	for _, p := range st {
		if p.Port == vhci && !p.Free() {
			if err := os.WriteFile(filepath.Join(m.vhciDir(), "detach"), []byte(strconv.Itoa(vhci)), 0); err != nil {
				return fmt.Errorf("detach port %d: %w", vhci+1, err)
			}
		}
	}
	return nil
}

func (m *Manager) List() api.USBList {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.listLocked()
}

func (m *Manager) listLocked() api.USBList {
	l := api.USBList{Ports: []api.USBPort{}}
	for _, p := range m.ports {
		l.Ports = append(l.Ports, p.USBPort)
	}
	sort.Slice(l.Ports, func(i, j int) bool { return l.Ports[i].Port < l.Ports[j].Port })
	return l
}

func (m *Manager) notifyLocked() {
	if m.o.Notify != nil {
		m.o.Notify(m.listLocked())
	}
}

func (m *Manager) rescan() {
	m.scan.Lock()
	defer m.scan.Unlock()
	st, err := m.status()
	if err != nil {
		return
	}
	byPort := map[int]vhciPort{}
	for _, p := range st {
		byPort[p.Port] = p
	}
	m.mu.Lock()
	changed := false
	var move []netdevMove
	for n, p := range m.ports {
		k := byPort[n]
		if !p.handed {
			continue
		}
		if k.Free() || k.State == vdevError {
			delete(m.ports, n)
			changed = true
			m.o.Logf("usb: %s left port %d", p.ID, p.Port)
			continue
		}
		next := p.USBPort
		next.BusID = k.BusID
		var nodes []Node
		if k.BusID != "" {
			dir := filepath.Join(m.o.Sys, "bus/usb/devices", k.BusID)
			next.Bus, next.Dev = readInt(filepath.Join(dir, "busnum")), readInt(filepath.Join(dir, "devnum"))
			next.Drivers = interfaceDrivers(dir)
			if real, err := filepath.EvalSymlinks(dir); err == nil {
				var netdevs []string
				nodes, netdevs = sysNodes(real)
				next.Nodes, next.Netdevs = nodeNames(nodes), withMoved(netdevs, p.moved)
				if p.Machine != "" {
					for _, n := range netdevs {
						if !p.moved[n] {
							move = append(move, netdevMove{p, n})
						}
					}
				}
			}
			if _, err := os.Lstat(filepath.Join(dir, "driver")); err == nil && next.Dev != 0 {
				next.State = api.USBAttached
			}
		}
		if !samePort(next, p.USBPort) {
			p.USBPort, p.nodes = next, nodes
			changed = true
		}
	}
	if changed {
		close(m.changed)
		m.changed = make(chan struct{})
		m.notifyLocked()
	}
	m.mu.Unlock()
	if changed {
		m.Mirror()
	}
	if len(move) > 0 && m.moveNetdevs(move) {
		m.ask()
	}
}

type netdevMove struct {
	p    *port
	name string
}

func (m *Manager) moveNetdevs(moves []netdevMove) bool {
	pids := map[string]int{}
	for _, mc := range m.o.Machines() {
		if !mc.Isolated {
			pids[mc.Name] = mc.PID
		}
	}
	move := m.o.MoveNetdev
	if move == nil {
		move = moveNetdev
	}
	moved := false
	for _, mv := range moves {
		pid := pids[mv.p.Machine]
		if pid == 0 {
			m.o.Logf("usb: %s: the machine %s does not run: %s stays in the guest", mv.p.ID, mv.p.Machine, mv.name)
			continue
		}
		if err := move(mv.name, pid); err != nil {
			m.o.Logf("usb: %s: %s into the machine %s: %v", mv.p.ID, mv.name, mv.p.Machine, err)
			continue
		}
		m.mu.Lock()
		if mv.p.moved == nil {
			mv.p.moved = map[string]bool{}
		}
		mv.p.moved[mv.name] = true
		m.mu.Unlock()
		m.o.Logf("usb: %s: %s moved into the machine %s", mv.p.ID, mv.name, mv.p.Machine)
		moved = true
	}
	return moved
}

func moveNetdev(name string, pid int) error {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return err
	}
	return netlink.LinkSetNsPid(link, pid)
}

func withMoved(netdevs []string, moved map[string]bool) []string {
	if len(moved) == 0 {
		return netdevs
	}
	out := append([]string{}, netdevs...)
	for n := range moved {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func samePort(a, b api.USBPort) bool {
	return a.State == b.State && a.BusID == b.BusID && a.Bus == b.Bus && a.Dev == b.Dev &&
		strings.Join(a.Drivers, ",") == strings.Join(b.Drivers, ",") &&
		strings.Join(a.Nodes, ",") == strings.Join(b.Nodes, ",") &&
		strings.Join(a.Netdevs, ",") == strings.Join(b.Netdevs, ",")
}

func readInt(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

func interfaceDrivers(dir string) []string {
	base := filepath.Base(dir)
	entries, _ := os.ReadDir(dir)
	var ifaces []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), base+":") {
			ifaces = append(ifaces, e.Name())
		}
	}
	sort.Strings(ifaces)
	var out []string
	for _, i := range ifaces {
		d := ""
		if l, err := os.Readlink(filepath.Join(dir, i, "driver")); err == nil {
			d = filepath.Base(l)
		}
		out = append(out, d)
	}
	return out
}

func (m *Manager) listen() {
	m.mu.Lock()
	if m.listening {
		m.mu.Unlock()
		return
	}
	m.listening = true
	m.mu.Unlock()
	m.enableFirmware()
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, unix.NETLINK_KOBJECT_UEVENT)
	if err == nil {
		err = unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK, Groups: 1})
	}
	if err != nil {
		m.o.Logf("usb: no uevents (%v): nodes made after an attach are seen at the next change", err)
		return
	}
	go func() {
		buf := make([]byte, 16<<10)
		for {
			n, _, err := unix.Recvfrom(fd, buf, 0)
			if err != nil {
				if err == unix.EINTR || err == unix.ENOBUFS {
					m.ask()
					continue
				}
				m.o.Logf("usb: the uevent listener stopped: %v", err)
				return
			}
			msg := string(buf[:n])
			if strings.Contains(msg, "\x00SUBSYSTEM=firmware\x00") {
				m.firmwareEvent(parseUeventMessage(msg))
			}
			if strings.Contains(msg, "vhci_hcd") {
				m.ask()
			}
		}
	}()
	go func() {
		for range m.kick {
			m.rescan()
		}
	}()
}

func (m *Manager) ask() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

func (m *Manager) MachinesChanged(name string, running bool) {
	m.mu.Lock()
	inUse := len(m.ports) > 0 || len(m.mirrored) > 0 || len(m.serial) > 0 || len(m.keys) > 0
	m.mu.Unlock()
	if !inUse {
		return
	}
	if running {
		m.mu.Lock()
		for _, p := range m.ports {
			if p.Machine == name {
				p.moved = nil
			}
		}
		m.mu.Unlock()
	}
	go func() {
		defer m.ask()
		for i := 0; running && i < 20; i++ {
			if slices.ContainsFunc(m.o.Machines(), func(mc Machine) bool { return mc.Name == name }) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		m.Mirror()
	}()
}

func (m *Manager) Mirror() {
	m.mirror.Lock()
	defer m.mirror.Unlock()
	machines := m.o.Machines()
	serial := append(m.serialNodes(), m.keyNodes()...)
	m.mu.Lock()
	want := map[string]map[string]Node{}
	pids := map[string]int{}
	for _, mc := range machines {
		if mc.Isolated || mc.PID == 0 {
			continue
		}
		pids[mc.Name] = mc.PID
		want[mc.Name] = map[string]Node{}
		for _, n := range serial {
			want[mc.Name][n.Name] = n
		}
		for _, p := range m.ports {
			if p.Machine != "" && p.Machine != mc.Name {
				continue
			}
			for _, n := range p.nodes {
				want[mc.Name][n.Name] = n
			}
		}
	}
	had := m.mirrored
	m.mirrored = map[string]map[string]Node{}
	for name, nodes := range want {
		if len(nodes) > 0 {
			m.mirrored[name] = nodes
		}
	}
	deny := map[string][]Node{}
	for _, mc := range machines {
		if mc.Isolated || mc.PID == 0 {
			continue
		}
		for _, p := range m.ports {
			if p.Machine != "" && p.Machine != mc.Name {
				deny[mc.Name] = append(deny[mc.Name], p.nodes...)
			}
		}
	}
	m.mu.Unlock()
	m.deny(machines, deny)
	for name, nodes := range want {
		root := fmt.Sprintf("/proc/%d/root", pids[name])
		for _, n := range nodes {
			if err := makeNode(root, n); err != nil {
				m.o.Logf("usb: machine %s: /dev/%s: %v", name, n.Name, err)
			}
		}
		for old, n := range had[name] {
			if _, keep := nodes[old]; !keep {
				removeNode(root, n)
			}
		}
	}
}

type denied struct {
	list DenyList
	pid  int
	set  string
}

func (m *Manager) deny(machines []Machine, deny map[string][]Node) {
	if m.o.DenyList == nil {
		return
	}
	running := map[string]Machine{}
	for _, mc := range machines {
		if !mc.Isolated && mc.PID != 0 && mc.Group != "" {
			running[mc.Group] = mc
		}
	}
	for group, d := range m.denied {
		mc, ok := running[group]
		if !ok && unix.Kill(d.pid, 0) == nil {
			continue
		}
		if !ok || mc.PID != d.pid {
			d.list.Close()
			delete(m.denied, group)
		}
	}
	for group, mc := range running {
		nodes := deny[mc.Name]
		d := m.denied[group]
		if d == nil && len(nodes) == 0 {
			continue
		}
		key := fmt.Sprint(nodes)
		if d != nil && d.set == key {
			continue
		}
		if d == nil {
			list, err := m.o.DenyList(group)
			if err != nil {
				m.o.Logf("usb: machine %s: no deny list: %v", mc.Name, err)
				continue
			}
			d = &denied{list: list, pid: mc.PID}
			m.denied[group] = d
		}
		if err := d.list.Set(nodes); err != nil {
			m.o.Logf("usb: machine %s: the deny list: %v", mc.Name, err)
			continue
		}
		d.set = key
	}
}

func makeNode(root string, n Node) error {
	p := filepath.Join(root, "dev", n.Name)
	if !strings.HasPrefix(p, filepath.Join(root, "dev")+"/") {
		return errors.New("outside /dev")
	}
	kind := uint32(unix.S_IFCHR)
	if n.Block {
		kind = unix.S_IFBLK
	}
	dev := int(unix.Mkdev(n.Major, n.Minor))
	var st unix.Stat_t
	if unix.Lstat(p, &st) == nil {
		if st.Mode&unix.S_IFMT == kind && int(st.Rdev) == dev {
			return nil
		}
		os.Remove(p)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	rule := ruleFor(n)
	if err := unix.Mknod(p, kind|rule.Mode, dev); err != nil {
		return err
	}
	gid, _ := groupID(filepath.Join(root, "etc/group"), rule.Group)
	if err := os.Lchown(p, 0, gid); err != nil {
		return err
	}
	return unix.Chmod(p, rule.Mode)
}

func removeNode(root string, n Node) {
	p := filepath.Join(root, "dev", n.Name)
	var st unix.Stat_t
	if unix.Lstat(p, &st) == nil && int(st.Rdev) == int(unix.Mkdev(n.Major, n.Minor)) {
		os.Remove(p)
	}
}
