package usb

import (
	"bufio"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type Node struct {
	Name         string
	Block        bool
	Major, Minor uint32
	Mode         uint32
}

type nodeRule struct {
	Group string
	Mode  uint32
}

func ruleFor(n Node) nodeRule {
	if n.Mode != 0 {
		return nodeRule{"", n.Mode}
	}
	base := filepath.Base(n.Name)
	switch {
	case strings.HasPrefix(n.Name, "bus/usb/"):
		return nodeRule{"plugdev", 0o664}
	case strings.HasPrefix(base, "ttyUSB"), strings.HasPrefix(base, "ttyACM"),
		strings.HasPrefix(n.Name, "cu."), strings.HasPrefix(n.Name, "tty."):
		return nodeRule{"dialout", 0o660}
	case n.Block, strings.HasPrefix(base, "sg"):
		return nodeRule{"disk", 0o660}
	case strings.HasPrefix(base, "video"), strings.HasPrefix(base, "media"), strings.HasPrefix(base, "v4l-subdev"):
		return nodeRule{"video", 0o660}
	case strings.HasPrefix(n.Name, "snd/"):
		return nodeRule{"audio", 0o660}
	case strings.HasPrefix(n.Name, "usb/lp"):
		return nodeRule{"lp", 0o660}
	case strings.HasPrefix(n.Name, "input/"):
		return nodeRule{"input", 0o660}
	}
	return nodeRule{"", 0o600}
}

func groupID(groupFile, name string) (int, bool) {
	if name == "" {
		return 0, false
	}
	f, err := os.Open(groupFile)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		parts := strings.Split(sc.Text(), ":")
		if len(parts) >= 3 && parts[0] == name {
			if id, err := strconv.Atoi(parts[2]); err == nil {
				return id, true
			}
		}
	}
	return 0, false
}

func sysNodes(dir string) (nodes []Node, netdevs []string) {
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && filepath.Base(filepath.Dir(path)) == "net" && path != dir {
			netdevs = append(netdevs, d.Name())
			return nil
		}
		if d.IsDir() || d.Name() != "uevent" {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		u := parseUevent(string(b))
		name, major, minor := u["DEVNAME"], u["MAJOR"], u["MINOR"]
		if name == "" || major == "" || minor == "" || strings.Contains(name, "..") || strings.HasPrefix(name, "/") {
			return nil
		}
		maj, err1 := strconv.ParseUint(major, 10, 32)
		min, err2 := strconv.ParseUint(minor, 10, 32)
		if err1 != nil || err2 != nil {
			return nil
		}
		block := u["DEVTYPE"] == "disk" || u["DEVTYPE"] == "partition"
		nodes = append(nodes, Node{Name: name, Block: block, Major: uint32(maj), Minor: uint32(min)})
		return nil
	})
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	sort.Strings(netdevs)
	return nodes, netdevs
}

func nodeNames(nodes []Node) []string {
	var out []string
	for _, n := range nodes {
		out = append(out, n.Name)
	}
	return out
}
