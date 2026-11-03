package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	api "fev/proto/agent"

	"fev/guest/agent"
	"fev/guest/internal/grpcwire"
	"fev/guest/internal/logbuf"
)

const engineDataPathAlias = "/var/lib/docker/"

type overlayLayers struct {
	lower       []string
	upper, work string
	other       [][2]string
}

func initPathOf(p string) (string, error) {
	rest, ok := strings.CutPrefix(path.Clean(p), engineDataPathAlias)
	if !ok {
		return "", fmt.Errorf("%q is not in the engine's data", p)
	}
	return engineData + "/" + rest, nil
}

func (s *system) containerLayers(ctx context.Context, id string) (*overlayLayers, error) {
	var c containerInspect
	if err := s.volumeCall(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, &c); err != nil {
		if errors.Is(err, agent.ErrNoVolume) {
			return nil, fmt.Errorf("no such container: %s", id)
		}
		return nil, err
	}
	o, snapshotter, err := layersOf(id, c)
	if err != nil || o != nil {
		return o, err
	}
	return snapshotLayers(ctx, snapshotter, id)
}

type containerInspect struct {
	ID    string `json:"Id"`
	State struct {
		Running, Paused, Restarting bool
	}
	Driver      string
	GraphDriver struct {
		Name string
		Data map[string]string
	}
}

func layersOf(id string, c containerInspect) (*overlayLayers, string, error) {
	if c.ID != id {
		return nil, "", fmt.Errorf("the engine described container %s as %q: name it by its full ID", id, c.ID)
	}
	if c.State.Running || c.State.Paused || c.State.Restarting {
		return nil, "", fmt.Errorf("the container %s runs: its files are changed only while it does not", id)
	}
	if d := c.GraphDriver.Data; d["UpperDir"] != "" {
		o := &overlayLayers{}
		var err error
		if o.upper, err = initPathOf(d["UpperDir"]); err != nil {
			return nil, "", err
		}
		if o.work, err = initPathOf(d["WorkDir"]); err != nil {
			return nil, "", err
		}
		for _, l := range strings.Split(d["LowerDir"], ":") {
			if l == "" {
				continue
			}
			p, err := initPathOf(l)
			if err != nil {
				return nil, "", err
			}
			o.lower = append(o.lower, p)
		}
		return o, "", nil
	}
	snapshotter := c.GraphDriver.Name
	if snapshotter == "" {
		snapshotter = c.Driver
	}
	if snapshotter != "overlayfs" {
		return nil, "", fmt.Errorf("the container's files are in the %q store, which fev does not change", snapshotter)
	}
	return nil, snapshotter, nil
}

const snapshotsMounts = "/containerd.services.snapshots.v1.Snapshots/Mounts"

func snapshotLayers(ctx context.Context, snapshotter, key string) (*overlayLayers, error) {
	sock := filepath.Join(engineRun, strings.TrimPrefix(containerdSocket, "/run/"))
	c := grpcwire.Unix(sock, map[string]string{"containerd-namespace": "moby"})
	defer c.Close()
	ans, err := c.Call(ctx, snapshotsMounts, append(grpcwire.String(1, snapshotter), grpcwire.String(2, key)...))
	if err != nil {
		return nil, fmt.Errorf("containerd's mounts of %s: %w", key, err)
	}
	f, err := grpcwire.Decode(ans)
	if err != nil {
		return nil, err
	}
	if len(f.Len[1]) != 1 {
		return nil, fmt.Errorf("containerd gave %d mounts for %s", len(f.Len[1]), key)
	}
	m, err := grpcwire.Decode(f.Len[1][0])
	if err != nil {
		return nil, err
	}
	if t := m.Str(1); t != "overlay" {
		return nil, fmt.Errorf("containerd mounts %s as %q, not an overlay", key, t)
	}
	o := &overlayLayers{}
	for _, raw := range m.Len[4] {
		k, v, _ := strings.Cut(string(raw), "=")
		switch k {
		case "lowerdir":
			for _, l := range strings.Split(v, ":") {
				p, err := initPathOf(l)
				if err != nil {
					return nil, err
				}
				o.lower = append(o.lower, p)
			}
		case "upperdir":
			if o.upper, err = initPathOf(v); err != nil {
				return nil, err
			}
		case "workdir":
			if o.work, err = initPathOf(v); err != nil {
				return nil, err
			}
		default:
			o.other = append(o.other, [2]string{k, v})
		}
	}
	if o.upper == "" || o.work == "" || len(o.lower) == 0 {
		return nil, fmt.Errorf("containerd's overlay of %s has no writable layer", key)
	}
	return o, nil
}

func mountOverlay(o *overlayLayers) (int, error) {
	fs, err := unix.Fsopen("overlay", unix.FSOPEN_CLOEXEC)
	if err != nil {
		return -1, fmt.Errorf("fsopen overlay: %w", err)
	}
	defer unix.Close(fs)
	set := func(k, v string) error {
		if v == "" {
			return unix.FsconfigSetFlag(fs, k)
		}
		if err := unix.FsconfigSetString(fs, k, v); err != nil {
			return fmt.Errorf("overlay option %s: %w", k, err)
		}
		return nil
	}
	for _, l := range o.lower {
		if err := set("lowerdir+", l); err != nil {
			return -1, err
		}
	}
	if err := set("upperdir", o.upper); err != nil {
		return -1, err
	}
	if err := set("workdir", o.work); err != nil {
		return -1, err
	}
	for _, kv := range o.other {
		if err := set(kv[0], kv[1]); err != nil {
			return -1, err
		}
	}
	if err := unix.FsconfigCreate(fs); err != nil {
		return -1, fmt.Errorf("make the overlay: %w", err)
	}
	m, err := unix.Fsmount(fs, unix.FSMOUNT_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("fsmount the overlay: %w", err)
	}
	return m, nil
}

func (s *system) ContainerRemove(ctx context.Context, p api.ContainerRemoveParams) (*api.ContainerRemoved, error) {
	o, err := s.containerLayers(ctx, p.Container)
	if err != nil {
		return nil, err
	}
	root, err := mountOverlay(o)
	if err != nil {
		return nil, err
	}
	defer unix.Close(root)
	r, err := removePaths(root, p.Paths)
	if err != nil {
		return nil, err
	}
	s.log.Logf(logbuf.Info, "engine: container %s: %d of its paths removed, %d were not there", p.Container[:min(12, len(p.Container))], r.Removed, r.Absent)
	return r, nil
}

func removePaths(root int, paths []string) (*api.ContainerRemoved, error) {
	var r api.ContainerRemoved
	for _, raw := range paths {
		rel := strings.TrimPrefix(path.Clean("/"+raw), "/")
		if rel == "" {
			return nil, fmt.Errorf("%q is the container's root", raw)
		}
		dir, base := path.Split(rel)
		if dir == "" {
			dir = "."
		}
		dfd, err := unix.Openat2(root, dir, &unix.OpenHow{
			Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
			Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV,
		})
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
			r.Absent++
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", raw, err)
		}
		err = removeAt(dfd, base)
		unix.Close(dfd)
		switch {
		case errors.Is(err, unix.ENOENT):
			r.Absent++
		case err != nil:
			return nil, fmt.Errorf("%s: %w", raw, err)
		default:
			r.Removed++
		}
	}
	return &r, nil
}

func removeAt(dfd int, name string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(dfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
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
	names, err := f.Readdirnames(-1)
	if err == nil {
		for _, n := range names {
			if err = removeAt(int(f.Fd()), n); err != nil && !errors.Is(err, unix.ENOENT) {
				break
			}
			err = nil
		}
	}
	f.Close()
	if err != nil {
		return err
	}
	return unix.Unlinkat(dfd, name, unix.AT_REMOVEDIR)
}
