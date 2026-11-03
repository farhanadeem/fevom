package machines

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"

	"golang.org/x/sys/unix"

	api "fev/proto/agent"
)

type recordArchive struct {
	Version int `json:"version"`
	HostUID int `json:"host_uid"`
	Record  struct {
		Name  string `json:"name"`
		Image struct {
			Arch, Distro, Variant, Version string
		} `json:"image"`
		Config struct {
			DefaultUsername string `json:"default_username"`
		} `json:"config"`
	} `json:"record"`
	Subvolumes []json.RawMessage `json:"subvolumes"`
}

func foreignConfig(config []byte) (archiveConfig, bool, error) {
	var probe map[string]json.RawMessage
	if json.Unmarshal(config, &probe) != nil || probe["record"] == nil {
		return archiveConfig{}, false, nil
	}
	var r recordArchive
	if err := json.Unmarshal(config, &r); err != nil {
		return archiveConfig{}, true, fmt.Errorf("the archive's record: %w", err)
	}
	if r.Version != 1 {
		return archiveConfig{}, true, fmt.Errorf("the archive's record is version %d; fev reads version 1", r.Version)
	}
	if len(r.Subvolumes) > 0 {
		return archiveConfig{}, true, fmt.Errorf("the archive holds %d nested subvolumes, which fev does not import", len(r.Subvolumes))
	}
	img := r.Record.Image
	variant := img.Variant
	if variant == "" {
		variant = "default"
	}
	uid := r.HostUID
	if uid == 0 {
		uid = 501
	}
	return archiveConfig{
		Version: 1, Name: r.Record.Name,
		Image: api.ImageRef{Distro: img.Distro, Release: img.Version, Arch: img.Arch, Variant: variant, Serial: "imported"},
		User:  api.MachineUser{Name: r.Record.Config.DefaultUsername, UID: uid},
	}, true, nil
}

var integrationDirs = []string{"/etc/profile.d", "/etc/ssh/ssh_config.d", "/etc/ssl/certs", "/usr/local/share/ca-certificates", "/usr/local/bin", "/usr/local/sbin", "/etc"}

var notIntegration = map[string]bool{"/run": true, "/tmp": true, "/var/run": true, "/var/tmp": true, "/mnt": true,
	"/media": true, "/srv": true, "/opt": true, "/home": true, "/dev": true, "/proc": true, "/sys": true, "/": true}

func foreignFixups(root string) ([]string, error) {
	rfd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: root, Err: err}
	}
	defer unix.Close(rfd)
	var said []string
	empty := map[string]bool{}
	for _, d := range integrationDirs {
		entries, err := readDirIn(rfd, d)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.Type()&os.ModeSymlink == 0 {
				continue
			}
			link := path.Join(d, e.Name())
			target, err := readlinkIn(rfd, link)
			if err != nil {
				continue
			}
			if !strings.HasPrefix(target, "/") {
				target = path.Join(d, target)
			}
			at := emptyAncestor(rfd, path.Clean("/"+target))
			if at == "" {
				continue
			}
			if err := removeEntryIn(rfd, link); err != nil {
				return said, err
			}
			empty[at] = true
			said = append(said, fmt.Sprintf("removed %s (a link into %s, empty)", link, at))
		}
	}
	dirs := make([]string, 0, len(empty))
	for d := range empty {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	for _, d := range dirs {
		if err := removeEntryIn(rfd, d); err == nil {
			said = append(said, "removed the empty folder "+d)
		}
	}
	r, err := restoreResolved(rfd)
	return append(said, r...), err
}

func emptyAncestor(rfd int, target string) string {
	if _, err := lstatIn(rfd, target); err == nil {
		return ""
	}
	for d := path.Dir(target); d != "/"; d = path.Dir(d) {
		st, err := lstatIn(rfd, d)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || notIntegration[d] || strings.HasPrefix(d, "/run/") || strings.HasPrefix(d, "/tmp/") {
			return ""
		}
		if entries, err := readDirIn(rfd, d); err != nil || len(entries) > 0 {
			return ""
		}
		return d
	}
	return ""
}

func restoreResolved(rfd int) ([]string, error) {
	const unit = "systemd-resolved.service"
	mask := "/etc/systemd/system/" + unit
	if t, err := readlinkIn(rfd, mask); err != nil || t != "/dev/null" {
		return nil, nil
	}
	var unitPath string
	var b []byte
	for _, d := range []string{"/usr/lib/systemd/system", "/lib/systemd/system"} {
		if f, err := readInRoot(rfd, path.Join(d, unit), 1<<20); err == nil && f != nil {
			unitPath, b = path.Join(d, unit), f
			break
		}
	}
	if unitPath == "" {
		return nil, nil
	}
	install := installSection(b)
	for _, kv := range install {
		switch kv[0] {
		case "WantedBy", "RequiredBy", "Alias":
			for _, t := range strings.Fields(kv[1]) {
				if t == "." || t == ".." || strings.ContainsAny(t, "/\x00") {
					return nil, fmt.Errorf("%s's %s= names %q, which is not a unit name", unitPath, kv[0], t)
				}
			}
		}
	}
	said := []string{"unmasked " + unit}
	if err := removeEntryIn(rfd, mask); err != nil {
		return nil, err
	}
	if err := removeAllIn(rfd, mask+".d"); err != nil {
		return said, err
	}
	for _, kv := range install {
		switch kv[0] {
		case "WantedBy", "RequiredBy":
			for _, t := range strings.Fields(kv[1]) {
				wants := "/etc/systemd/system/" + t + map[string]string{"WantedBy": ".wants", "RequiredBy": ".requires"}[kv[0]]
				if err := mkdirInRoot(rfd, wants); err != nil {
					return said, err
				}
				if err := symlinkIn(rfd, unitPath, path.Join(wants, unit)); err != nil {
					return said, err
				}
				said = append(said, "enabled "+unit+" for "+t)
			}
		case "Alias":
			for _, a := range strings.Fields(kv[1]) {
				if err := symlinkIn(rfd, unitPath, "/etc/systemd/system/"+a); err != nil {
					return said, err
				}
			}
		}
	}
	if _, err := lstatIn(rfd, "/etc/resolv.conf"); errors.Is(err, unix.ENOENT) {
		if err := symlinkIn(rfd, "../run/systemd/resolve/stub-resolv.conf", "/etc/resolv.conf"); err != nil {
			return said, err
		}
		said = append(said, "linked /etc/resolv.conf to systemd-resolved's stub")
	}
	return said, nil
}

func parentIn(rfd int, p string) (int, string, error) {
	rel := strings.Trim(path.Clean("/"+p), "/")
	if rel == "" {
		return -1, "", fmt.Errorf("%q is the root", p)
	}
	dir, base := path.Split(rel)
	if dir == "" {
		dir = "."
	}
	fd, err := unix.Openat2(rfd, dir, &unix.OpenHow{Flags: unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: inRoot})
	if err != nil {
		return -1, "", &os.PathError{Op: "open", Path: dir, Err: err}
	}
	return fd, base, nil
}

func lstatIn(rfd int, p string) (unix.Stat_t, error) {
	var st unix.Stat_t
	pfd, base, err := parentIn(rfd, p)
	if err != nil {
		return st, err
	}
	defer unix.Close(pfd)
	err = unix.Fstatat(pfd, base, &st, unix.AT_SYMLINK_NOFOLLOW)
	return st, err
}

func readlinkIn(rfd int, p string) (string, error) {
	pfd, base, err := parentIn(rfd, p)
	if err != nil {
		return "", err
	}
	defer unix.Close(pfd)
	buf := make([]byte, unix.PathMax)
	n, err := unix.Readlinkat(pfd, base, buf)
	if err != nil {
		return "", err
	}
	return string(buf[:n]), nil
}

func readDirIn(rfd int, d string) ([]os.DirEntry, error) {
	rel := strings.Trim(path.Clean("/"+d), "/")
	if rel == "" {
		rel = "."
	}
	fd, err := unix.Openat2(rfd, rel, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: inRoot})
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), d)
	defer f.Close()
	return f.ReadDir(-1)
}

func removeEntryIn(rfd int, p string) error {
	pfd, base, err := parentIn(rfd, p)
	if err != nil {
		return err
	}
	defer unix.Close(pfd)
	err = unix.Unlinkat(pfd, base, 0)
	if errors.Is(err, unix.EISDIR) {
		err = unix.Unlinkat(pfd, base, unix.AT_REMOVEDIR)
	}
	return err
}

func removeAllIn(rfd int, p string) error {
	pfd, base, err := parentIn(rfd, p)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(pfd)
	return removeAllAt(pfd, base)
}

func removeAllAt(dfd int, name string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(dfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return unix.Unlinkat(dfd, name, 0)
	}
	fd, err := unix.Openat(dfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), name)
	entries, err := f.ReadDir(-1)
	if err == nil {
		for _, e := range entries {
			if err = removeAllAt(fd, e.Name()); err != nil {
				break
			}
		}
	}
	f.Close()
	if err != nil {
		return err
	}
	return unix.Unlinkat(dfd, name, unix.AT_REMOVEDIR)
}

func symlinkIn(rfd int, target, link string) error {
	pfd, base, err := parentIn(rfd, link)
	if err != nil {
		return err
	}
	defer unix.Close(pfd)
	if err := unix.Unlinkat(pfd, base, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	return unix.Symlinkat(target, pfd, base)
}

func installSection(b []byte) [][2]string {
	var out [][2]string
	in := false
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(l, "["):
			in = l == "[Install]"
		case in && strings.Contains(l, "=") && !strings.HasPrefix(l, "#"):
			k, v, _ := strings.Cut(l, "=")
			out = append(out, [2]string{strings.TrimSpace(k), strings.TrimSpace(v)})
		}
	}
	return out
}
