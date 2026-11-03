package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestAContainersLayersAreFoundAndARunningOneIsRefused(t *testing.T) {
	id := strings.Repeat("c", 64)
	graph := func() containerInspect {
		var c containerInspect
		c.ID, c.Driver = id, "overlay2"
		c.GraphDriver.Name = "overlay2"
		c.GraphDriver.Data = map[string]string{
			"LowerDir":  "/var/lib/docker/overlay2/a-init/diff:/var/lib/docker/overlay2/l1/diff",
			"UpperDir":  "/var/lib/docker/overlay2/a/diff",
			"WorkDir":   "/var/lib/docker/overlay2/a/work",
			"MergedDir": "/var/lib/docker/overlay2/a/merged",
		}
		return c
	}
	o, snap, err := layersOf(id, graph())
	if err != nil || snap != "" || o.upper != engineData+"/overlay2/a/diff" || o.work != engineData+"/overlay2/a/work" ||
		len(o.lower) != 2 || o.lower[0] != engineData+"/overlay2/a-init/diff" {
		t.Fatalf("the graph driver's: %+v %q %v", o, snap, err)
	}
	for name, change := range map[string]func(*containerInspect){
		"running":     func(c *containerInspect) { c.State.Running = true },
		"paused":      func(c *containerInspect) { c.State.Paused = true },
		"restarting":  func(c *containerInspect) { c.State.Restarting = true },
		"another ID":  func(c *containerInspect) { c.ID = strings.Repeat("d", 64) },
		"out of data": func(c *containerInspect) { c.GraphDriver.Data["UpperDir"] = "/elsewhere/diff" },
		"another store": func(c *containerInspect) {
			c.GraphDriver.Data, c.GraphDriver.Name, c.Driver = nil, "btrfs", "btrfs"
		},
	} {
		c := graph()
		change(&c)
		if o, _, err := layersOf(id, c); err == nil {
			t.Errorf("%s: taken: %+v", name, o)
		}
	}
	var cd containerInspect
	cd.ID, cd.Driver = id, "overlayfs"
	if o, snap, err := layersOf(id, cd); err != nil || o != nil || snap != "overlayfs" {
		t.Errorf("the containerd store's: %+v %q %v", o, snap, err)
	}
}

func TestPathsAreRemovedInsideTheContainersRootAlone(t *testing.T) {
	top := t.TempDir()
	root := filepath.Join(top, "root")
	outside := filepath.Join(top, "outside")
	for _, d := range []string{root + "/etc", root + "/srv/app/sub", outside} {
		os.MkdirAll(d, 0o755)
	}
	os.WriteFile(filepath.Join(root, "etc/issue"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "srv/app/sub/y"), []byte("y"), 0o644)
	os.WriteFile(filepath.Join(outside, "keep"), []byte("keep"), 0o644)
	os.Symlink(outside, filepath.Join(root, "out"))
	os.Symlink(filepath.Join(outside, "keep"), filepath.Join(root, "etc/keeplink"))
	rfd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(rfd)
	r, err := removePaths(rfd, []string{"/etc/issue", "/srv/app", "/etc/keeplink", "/out/keep", "/../../etc/nothing", "/gone"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Removed != 3 || r.Absent != 3 {
		t.Errorf("removed %d, absent %d", r.Removed, r.Absent)
	}
	for _, p := range []string{"etc/issue", "srv/app", "etc/keeplink"} {
		if _, err := os.Lstat(filepath.Join(root, p)); err == nil {
			t.Errorf("%s is left", p)
		}
	}
	if b, err := os.ReadFile(filepath.Join(outside, "keep")); err != nil || string(b) != "keep" {
		t.Errorf("outside the root: %q %v", b, err)
	}
	if _, err := removePaths(rfd, []string{"/"}); err == nil {
		t.Error("the root itself was taken")
	}
}
