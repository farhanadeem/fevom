package daemon

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"fev/host/docker/fakeguest"
	"fev/host/migrate"
	"fev/host/migrate/fakeengine"
	api "fev/proto/daemon"
)

func TestAMigrationThroughTheDaemon(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "fmd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	home, _ = filepath.EvalSymlinks(home)
	srcSock := filepath.Join(home, ".docker", "run", "docker.sock")
	os.MkdirAll(filepath.Dir(srcSock), 0o755)
	src := fakeengine.New("DD-ENGINE", "docker-desktop", "aarch64")
	src.OS = "Docker Desktop"
	src.AddImage(fakeengine.Image{ID: "sha256:" + strings.Repeat("1", 64), Tags: []string{"alpine:3.20"}, Size: 1 << 20})
	src.AddVolume(fakeengine.Volume{Name: "pgdata", Labels: map[string]string{"com.docker.compose.project": "shop"},
		Files: map[string]fakeengine.File{"PG_VERSION": {Data: "17\n"}, "base/1": {Data: "rows"}}})
	src.AddNetwork(map[string]any{"Name": "shop_default", "Driver": "bridge", "Scope": "local"})
	if err := src.Serve(srcSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(src.Close)
	dst := fakeengine.New("FEV", "fev", "aarch64")
	dstSock := filepath.Join(home, "fev-docker.sock")
	if err := dst.Serve(dstSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dst.Close)
	readers := filepath.Join(home, "readers")
	os.MkdirAll(readers, 0o755)
	os.WriteFile(filepath.Join(readers, "fev-migrate-reader-arm64"), []byte("\x7fELF"), 0o755)

	f := machinesDaemon(t, func(m *Machines) {
		m.Migrate = MigrateOptions{Readers: readers, DockerSocket: dstSock,
			Env: func() migrate.Env {
				return migrate.Env{Home: home, SystemSocket: filepath.Join(home, "no.sock")}
			}}
	})
	if _, err := f.c.VMStart(bg, api.StartParams{}); err != nil {
		t.Fatal(err)
	}
	f.running()

	sources, err := f.c.MigrateSources(bg)
	if err != nil || len(sources) != 1 || sources[0].ID != "DD-ENGINE" || sources[0].Kind != api.SourceDockerDesktop || sources[0].Volumes != 1 {
		t.Fatalf("sources %+v %v", sources, err)
	}
	for _, bad := range []api.MigrateParams{{}, {Source: "nosuch"}, {Source: "desktop-linux", Kinds: []string{"pods"}}} {
		if _, err := f.c.DockerMigrate(bg, bad); err == nil {
			t.Errorf("%+v was taken", bad)
		}
	}
	dry, err := f.c.DockerMigrate(bg, api.MigrateParams{Source: api.SourceDockerDesktop, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	end := f.ended(dry.ID)
	var r api.MigrateResult
	json.Unmarshal(end.Result, &r)
	if end.State != api.OperationDone || !r.DryRun || r.Copied != 3 || len(dst.Names("images")) != 0 {
		t.Fatalf("the dry run: %+v %+v", end, r)
	}

	op, err := f.c.DockerMigrate(bg, api.MigrateParams{Source: "DD-ENGINE", Kinds: []string{"images", "volumes", "networks"}})
	if err != nil || op.Method != api.MethodDockerMigrate || op.Target != "unix://"+srcSock {
		t.Fatalf("%+v %v", op, err)
	}
	if _, err := f.c.DockerMigrate(bg, api.MigrateParams{Source: "DD-ENGINE"}); err == nil || !strings.Contains(err.Error(), "one at a time") {
		t.Errorf("a second migration at once: %v", err)
	}
	end = f.ended(op.ID)
	json.Unmarshal(end.Result, &r)
	if end.State != api.OperationDone || r.Copied != 3 || r.Failed != 0 {
		t.Fatalf("the migration: %+v %+v", end, r)
	}
	var got fakeguest.VolumeData
	f.fakeEngine(http.MethodGet, "/_fake/volume-data/pgdata", nil, &got)
	if got.Files["PG_VERSION"] != "17\n" || got.Files["base/1"] != "rows" || got.Labels["com.docker.compose.project"] != "shop" ||
		!strings.HasPrefix(got.Labels[migrate.MarkLabel], "volume:pgdata@DD-ENGINE") {
		t.Errorf("the volume in fev: %+v", got)
	}
	f.mu.Lock()
	ops := f.progress[op.ID]
	f.mu.Unlock()
	items := map[string]bool{}
	for _, p := range ops {
		if len(p.Item) > 0 {
			var it api.MigrateItem
			json.Unmarshal(p.Item, &it)
			items[it.Kind+" "+it.Name] = true
		}
	}
	for _, k := range []string{"image alpine:3.20", "volume pgdata", "network shop_default"} {
		if !items[k] {
			t.Errorf("%s was not told as it ended: %v", k, items)
		}
	}
	for _, n := range src.Names("containers") {
		t.Errorf("the source is left a container: %s", n)
	}
	rec, err := migrate.LoadRecord(filepath.Join(f.layout.Home, "migrate"), "DD-ENGINE")
	if err != nil || rec.Pending() || rec.Socket != "unix://"+srcSock {
		t.Errorf("the record: %+v %v", rec, err)
	}
}

func TestOtherShapesOfVolumeArchiveAreImported(t *testing.T) {
	f := machinesDaemon(t)
	if _, err := f.c.VMStart(bg, api.StartParams{}); err != nil {
		t.Fatal(err)
	}
	f.running()
	dir := t.TempDir()
	files := map[string]string{"a": "owned\n", "d/b": "in a folder\n"}
	var plain bytes.Buffer
	tw := tar.NewWriter(&plain)
	tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0o755})
	for _, n := range []string{"a", "d/b"} {
		tw.WriteHeader(&tar.Header{Name: n, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(files[n])), Uid: 1234, Gid: 5678})
		io.WriteString(tw, files[n])
	}
	tw.Close()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, b, 0o644)
		return p
	}
	zst := func(b []byte) []byte {
		var out bytes.Buffer
		zw, _ := zstd.NewWriter(&out)
		zw.Write(b)
		zw.Close()
		return out.Bytes()
	}
	meta := []byte(`{"version":1,"name":"made-up-vol","created_at":"2026-10-30T14:24:04Z"}`)
	payload := append([]byte{0xcc, 0x1a, 0xb5, 0x07, 1, 0, 1, 0}, meta...)
	var other bytes.Buffer
	binary.Write(&other, binary.LittleEndian, uint32(0x184D2A5C))
	binary.Write(&other, binary.LittleEndian, uint32(len(payload)))
	other.Write(payload)
	other.Write(zst(plain.Bytes()))
	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	gw.Write(plain.Bytes())
	gw.Close()
	for _, c := range []struct{ path, name, want string }{
		{write("other.tar.zst", other.Bytes()), "", "made-up-vol"},
		{write("plain.tar", plain.Bytes()), "plain1", "plain1"},
		{write("plain.tar.gz", gz.Bytes()), "plain2", "plain2"},
		{write("plain.tar.zst", zst(plain.Bytes())), "plain3", "plain3"},
	} {
		op, err := f.c.ImportVolume(bg, api.VolumesImportParams{Path: c.path, Name: c.name})
		if err != nil {
			t.Fatalf("%s: %v", c.path, err)
		}
		end := f.ended(op.ID)
		var v api.Volume
		json.Unmarshal(end.Result, &v)
		if end.State != api.OperationDone || v.Name != c.want {
			t.Fatalf("%s: %+v", c.path, end)
		}
		var got fakeguest.VolumeData
		f.fakeEngine(http.MethodGet, "/_fake/volume-data/"+c.want, nil, &got)
		if got.Files["a"] != files["a"] || got.Files["d/b"] != files["d/b"] {
			t.Errorf("%s: %+v", c.want, got)
		}
	}
	if _, err := f.c.ImportVolume(bg, api.VolumesImportParams{Path: write("noname.tar", plain.Bytes())}); err == nil || !strings.Contains(err.Error(), "no name") {
		t.Errorf("a plain tar with no name: %v", err)
	}
	var mach bytes.Buffer
	tw = tar.NewWriter(&mach)
	tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0o755})
	tw.WriteHeader(&tar.Header{Name: "_maker/v1/config.json", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2})
	io.WriteString(tw, "{}")
	tw.Close()
	if _, err := f.c.ImportVolume(bg, api.VolumesImportParams{Path: write("m.tar.zst", zst(mach.Bytes())), Name: "x1"}); err == nil || !strings.Contains(err.Error(), "fev import") {
		t.Errorf("a machine's archive: %v", err)
	}
}

func TestALookAtTheSourcesDuringAMigrationLeavesItsReaderAndPause(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "fmd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	home, _ = filepath.EvalSymlinks(home)
	srcSock := filepath.Join(home, ".docker", "run", "docker.sock")
	os.MkdirAll(filepath.Dir(srcSock), 0o755)
	src := fakeengine.New("DD-ENGINE", "docker-desktop", "aarch64")
	src.OS = "Docker Desktop"
	src.AddImage(fakeengine.Image{ID: "sha256:" + strings.Repeat("1", 64), Tags: []string{"alpine:3.20"}, Size: 1 << 20})
	src.AddVolume(fakeengine.Volume{Name: "pgdata", Files: map[string]fakeengine.File{"PG_VERSION": {Data: "17\n"}}})
	src.AddContainer(fakeengine.Container{Inspect: map[string]any{
		"Id": strings.Repeat("d", 64), "Name": "/db", "Image": "sha256:" + strings.Repeat("1", 64),
		"Config": map[string]any{"Image": "alpine:3.20"}, "HostConfig": map[string]any{},
		"State":  map[string]any{"Status": "running", "Running": true, "Paused": false},
		"Mounts": []any{map[string]any{"Type": "volume", "Name": "pgdata", "Destination": "/var/lib/postgresql/data"}},
	}})
	stall := make(chan struct{})
	src.StallReads = stall
	if err := src.Serve(srcSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(src.Close)
	dst := fakeengine.New("FEV", "fev", "aarch64")
	dstSock := filepath.Join(home, "fev-docker.sock")
	if err := dst.Serve(dstSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dst.Close)
	readers := filepath.Join(home, "readers")
	os.MkdirAll(readers, 0o755)
	os.WriteFile(filepath.Join(readers, "fev-migrate-reader-arm64"), []byte("\x7fELF"), 0o755)
	f := machinesDaemon(t, func(m *Machines) {
		m.Migrate = MigrateOptions{Readers: readers, DockerSocket: dstSock,
			Env: func() migrate.Env {
				return migrate.Env{Home: home, SystemSocket: filepath.Join(home, "no.sock")}
			}}
	})
	if _, err := f.c.VMStart(bg, api.StartParams{}); err != nil {
		t.Fatal(err)
	}
	f.running()
	op, err := f.c.DockerMigrate(bg, api.MigrateParams{Source: "DD-ENGINE", Kinds: []string{"volumes"}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-src.Stalled():
	case <-time.After(10 * time.Second):
		t.Fatal("the read did not begin")
	}
	readerThere := func() bool {
		for _, n := range src.Names("containers") {
			if strings.HasPrefix(n, "fev-migrate-reader-") {
				return true
			}
		}
		return false
	}
	paused := func() bool {
		c, _ := src.Container("db")
		return c.Inspect["State"].(map[string]any)["Paused"] == true
	}
	if !readerThere() || !paused() {
		t.Fatalf("during the read: reader %v, db paused %v", readerThere(), paused())
	}
	if _, err := f.c.MigrateSources(bg); err != nil {
		t.Fatal(err)
	}
	f.m.migratePutBack(nil)
	if !readerThere() || !paused() {
		t.Errorf("after a look: reader %v, db paused %v", readerThere(), paused())
	}
	close(stall)
	end := f.ended(op.ID)
	var r api.MigrateResult
	json.Unmarshal(end.Result, &r)
	if end.State != api.OperationDone || r.Copied != 1 || r.Failed != 0 {
		t.Fatalf("the migration: %+v %+v", end, r)
	}
	if readerThere() || paused() {
		t.Errorf("after the migration: reader %v, db paused %v", readerThere(), paused())
	}
}
