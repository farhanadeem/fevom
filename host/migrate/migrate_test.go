package migrate

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"fev/host/migrate/fakeengine"
	"fev/proto/agent"
	api "fev/proto/daemon"
)

type sink struct {
	dst     *fakeengine.Engine
	mu      sync.Mutex
	imports []agent.VolumeImportParams
}

func (s *sink) ImportVolume(ctx context.Context, p agent.VolumeImportParams, r io.Reader) (int64, error) {
	files, err := fakeengine.ReadTree(r)
	if err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.imports = append(s.imports, p)
	s.mu.Unlock()
	if p.Layout != agent.VolumeLayoutRoot {
		return 0, fmt.Errorf("layout %q", p.Layout)
	}
	if err := s.dst.PutVolume(fakeengine.Volume{Name: p.Name, Labels: p.Labels, Files: files}, p.Into); err != nil {
		return 0, err
	}
	return int64(len(files)) + 1, nil
}

func (s *sink) RemovePaths(ctx context.Context, container string, paths []string) error {
	return s.dst.RemoveFiles(container, paths)
}

const (
	alpineID = "sha256:a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	nginxID  = "sha256:b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"
	pgID     = "sha256:c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"
	builtID  = "sha256:d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4"
	strayID  = "sha256:e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5"
	ddID     = "sha256:f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6"
	anonVol  = "0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a"
	anonFree = "9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f"
)

func cid(n int) string {
	s := sha256.Sum256([]byte(fmt.Sprint(n)))
	return hex.EncodeToString(s[:])
}

func container(n int, name, image, imageID string, running bool, mounts []any, nets map[string]any, hc map[string]any, cfg map[string]any) fakeengine.Container {
	if hc == nil {
		hc = map[string]any{}
	}
	if cfg == nil {
		cfg = map[string]any{}
	}
	cfg["Image"] = image
	if _, ok := cfg["Hostname"]; !ok {
		cfg["Hostname"] = cid(n)[:12]
	}
	if nets == nil {
		nets = map[string]any{"bridge": map[string]any{}}
	}
	status := "exited"
	if running {
		status = "running"
	}
	if hc["Runtime"] == nil {
		hc["Runtime"] = "runc"
	}
	return fakeengine.Container{Inspect: map[string]any{
		"Id": cid(n), "Name": "/" + name, "Image": imageID, "Config": cfg, "HostConfig": hc,
		"State": map[string]any{"Status": status, "Running": running, "Paused": false}, "Mounts": mounts,
		"NetworkSettings": map[string]any{"Networks": nets},
	}, Files: map[string]fakeengine.File{}}
}

type rig struct {
	src, dst *fakeengine.Engine
	srcE     *Engine
	dstE     *Engine
	sink     *sink
	home     string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "fmg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	r := &rig{src: fakeengine.New("SRC-ENGINE-1", "other-vm", "aarch64"), dst: fakeengine.New("FEV-ENGINE", "fev", "aarch64"), home: dir}
	r.src.OS = "Some Desktop"
	r.dst.DefaultRuntime = "fev-runc"
	if err := r.src.Serve(filepath.Join(dir, "src.sock")); err != nil {
		t.Fatal(err)
	}
	if err := r.dst.Serve(filepath.Join(dir, "dst.sock")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.src.Close)
	t.Cleanup(r.dst.Close)
	r.sink = &sink{dst: r.dst}
	s := r.src
	s.AddNetwork(map[string]any{"Name": "bridge", "Driver": "bridge", "Scope": "local"})
	s.AddNetwork(map[string]any{"Id": "n1id", "Name": "shop_default", "Driver": "bridge", "Scope": "local",
		"Labels": map[string]any{"com.docker.compose.network": "default"},
		"IPAM":   map[string]any{"Driver": "default", "Config": []any{map[string]any{"Subnet": "172.30.0.0/24"}}}})
	s.AddNetwork(map[string]any{"Id": "swarmid", "Name": "ingress", "Driver": "overlay", "Scope": "swarm"})
	s.AddImage(fakeengine.Image{ID: alpineID, Tags: []string{"alpine:3.20"}, Size: 8 << 20, Digests: []string{"alpine@sha256:aaaa"}})
	s.AddImage(fakeengine.Image{ID: nginxID, Tags: []string{"nginx:alpine", "nginx:1.29"}, Size: 25 << 20})
	s.AddImage(fakeengine.Image{ID: pgID, Tags: []string{"postgres:17"}, Size: 90 << 20, Volumes: []string{"/var/lib/postgresql/data"}})
	s.AddImage(fakeengine.Image{ID: builtID, Size: 12 << 20})
	s.AddImage(fakeengine.Image{ID: strayID, Size: 3 << 20})
	s.AddImage(fakeengine.Image{ID: ddID, Tags: []string{"docker/desktop-kubernetes:v1"}, Size: 50 << 20})
	s.AddVolume(fakeengine.Volume{Name: "shop_data", Labels: map[string]string{"com.docker.compose.project": "shop"}, Files: map[string]fakeengine.File{
		"owned.txt": {Data: "owned by 1234:5678\n", Mode: 0o640, UID: 1234, GID: 5678, Xattrs: map[string]string{"user.fev": "value"}},
		"dir":       {Dir: true, Mode: 0o755},
		"dir/link":  {Link: "../owned.txt", Mode: 0o777},
		"sock":      {Data: "a socket"},
	}})
	s.AddVolume(fakeengine.Volume{Name: "scratch", Options: map[string]string{"type": "tmpfs", "device": "tmpfs"}})
	s.AddVolume(fakeengine.Volume{Name: anonVol, Labels: map[string]string{anonLabel: ""}, Files: map[string]fakeengine.File{"PG_VERSION": {Data: "17\n"}}})
	s.AddVolume(fakeengine.Volume{Name: anonFree, Labels: map[string]string{anonLabel: ""}, Files: map[string]fakeengine.File{"left": {Data: "x"}}})
	s.AddVolume(fakeengine.Volume{Name: "plugin-vol", Driver: "sshfs"})
	web := container(1, "shop-web-1", "nginx:alpine", nginxID, true,
		[]any{map[string]any{"Type": "volume", "Name": "shop_data", "Destination": "/data"}},
		map[string]any{"shop_default": map[string]any{"Aliases": []any{"web", cid(1)[:12]}, "IPAMConfig": map[string]any{"IPv4Address": "172.30.0.10"}}},
		map[string]any{"Binds": []any{"shop_data:/data"}, "NetworkMode": "shop_default",
			"PortBindings": map[string]any{"80/tcp": []any{map[string]any{"HostPort": "8080"}}}},
		map[string]any{"Labels": map[string]any{"com.docker.compose.project": "shop"}})
	web.Changes = map[string]int{"/etc": 0, "/etc/nginx/conf.d/extra.conf": 1, "/usr/share/nginx/html/index.html": 2, "/var/cache/app": 1, "/var/cache/app/a": 1}
	web.Files["etc/nginx/conf.d/extra.conf"] = fakeengine.File{Data: "server {}\n", Mode: 0o644}
	web.Files["etc"] = fakeengine.File{Dir: true, Mode: 0o755}
	web.Files["var/cache/app"] = fakeengine.File{Dir: true, Mode: 0o750, UID: 101}
	web.Files["var/cache/app/a"] = fakeengine.File{Data: "cached", Mode: 0o600, UID: 101}
	web.Changes["/data"] = 1
	web.Changes["/data/inside"] = 1
	web.Files["data/inside"] = fakeengine.File{Data: "the volume's", Mode: 0o644}
	s.AddContainer(web)
	s.AddContainer(container(2, "shop-db-1", "postgres:17", pgID, true,
		[]any{map[string]any{"Type": "volume", "Name": anonVol, "Destination": "/var/lib/postgresql/data"}},
		map[string]any{"shop_default": map[string]any{"Aliases": []any{"db"}}}, map[string]any{"NetworkMode": "shop_default"}, nil))
	s.AddContainer(container(3, "sidecar", "alpine:3.20", alpineID, false, nil, nil,
		map[string]any{"NetworkMode": "container:" + cid(1)[:12], "Runtime": "runc"}, nil))
	s.AddContainer(container(4, "built", builtID, builtID, false, nil, nil, nil, map[string]any{"Hostname": "custom"}))
	s.AddContainer(container(5, "k8s_pod_x", "alpine:3.20", alpineID, true, nil, nil, nil,
		map[string]any{"Labels": map[string]any{"io.kubernetes.pod.name": "x"}}))
	s.AddContainer(container(6, "fev-migrate-reader-old", "alpine:3.20", alpineID, false, nil, nil, nil,
		map[string]any{"Labels": map[string]any{ReaderLabel: "reader", HomeLabel: HomeID(dir)}}))
	s.AddContainer(container(10, "other-home-reader", "alpine:3.20", alpineID, false, nil, nil, nil,
		map[string]any{"Labels": map[string]any{ReaderLabel: "reader", HomeLabel: HomeID("/elsewhere")}}))
	ctx := context.Background()
	if r.srcE, err = Dial(ctx, "unix://"+filepath.Join(dir, "src.sock")); err != nil {
		t.Fatal(err)
	}
	if r.dstE, err = Dial(ctx, "unix://"+filepath.Join(dir, "dst.sock")); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) migration(t *testing.T, p api.MigrateParams) *Migration {
	t.Helper()
	rec, err := LoadRecord(filepath.Join(r.home, "migrate"), "SRC-ENGINE-1")
	if err != nil {
		t.Fatal(err)
	}
	return &Migration{Src: r.srcE, Dst: r.dstE, Sink: r.sink, Record: rec,
		Source: api.MigrateSource{ID: "SRC-ENGINE-1", Socket: r.srcE.Host, State: api.SourceRunning},
		Opt: Options{MigrateParams: p, Home: HomeID(r.home), Readers: func(arch string) ([]byte, error) {
			if arch != "arm64" {
				return nil, fmt.Errorf("arch %s", arch)
			}
			return []byte("\x7fELF the reader"), nil
		}}}
}

func actions(res *api.MigrateResult) map[string]string {
	out := map[string]string{}
	for _, it := range res.Items {
		out[it.Kind+" "+it.Name] = it.Action
	}
	return out
}

func reasons(res *api.MigrateResult) map[string]string {
	out := map[string]string{}
	for _, it := range res.Items {
		out[it.Kind+" "+it.Name] = it.Reason
	}
	return out
}

func TestAMigrationCopiesEveryKindAndASecondCopiesNothing(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	var items []api.MigrateItem
	var mu sync.Mutex
	m := r.migration(t, api.MigrateParams{})
	m.Hooks.Item = func(_ string, it api.MigrateItem) {
		mu.Lock()
		items = append(items, it)
		mu.Unlock()
	}
	res, err := m.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != len(res.Items) {
		t.Errorf("%d items told, %d in the result", len(items), len(res.Items))
	}
	want := map[string]string{
		"network shop_default":               api.MigrateCopy,
		"image alpine:3.20":                  api.MigrateCopy,
		"image nginx:alpine":                 api.MigrateCopy,
		"image postgres:17":                  api.MigrateCopy,
		"image " + short(builtID[7:]):        api.MigrateCopy,
		"image " + short(strayID[7:]):        api.MigrateSkipped,
		"image docker/desktop-kubernetes:v1": api.MigrateSkipped,
		"volume shop_data":                   api.MigrateCopy,
		"volume scratch":                     api.MigrateCopy,
		"volume " + anonFree:                 api.MigrateCopy,
		"volume plugin-vol":                  api.MigrateSkipped,
		"container shop-web-1":               api.MigrateCopy,
		"container shop-db-1":                api.MigrateCopy,
		"container sidecar":                  api.MigrateCopy,
		"container built":                    api.MigrateCopy,
		"container k8s_pod_x":                api.MigrateSkipped,
	}
	got := actions(res)
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q (%s)", k, got[k], v, reasons(res)[k])
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("an item not expected: %s %s", k, got[k])
		}
	}
	if res.Failed != 0 || res.Copied == 0 || len(res.Warnings) == 0 {
		t.Errorf("counts %d copied %d failed; warnings %q", res.Copied, res.Failed, res.Warnings)
	}
	names := strings.Join(r.dst.Names("images"), " ")
	for _, n := range []string{"alpine:3.20", "nginx:alpine", "nginx:1.29", "postgres:17", builtID} {
		if !strings.Contains(names, n) {
			t.Errorf("fev has no %s: %s", n, names)
		}
	}
	v, ok := r.dst.Volume("shop_data")
	if !ok {
		t.Fatal("no shop_data in fev")
	}
	if f := v.Files["owned.txt"]; f.UID != 1234 || f.GID != 5678 || f.Mode != 0o640 || f.Xattrs["user.fev"] != "value" || f.Data != "owned by 1234:5678\n" {
		t.Errorf("owned.txt: %+v", f)
	}
	if v.Files["dir/link"].Link != "../owned.txt" || v.Labels["com.docker.compose.project"] != "shop" || !strings.HasPrefix(v.Labels[MarkLabel], "volume:shop_data@") {
		t.Errorf("shop_data: %+v", v)
	}
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "sock: a socket") {
		t.Errorf("the socket is not named: %q", res.Warnings)
	}
	if v, _ := r.dst.Volume("scratch"); v.Options["type"] != "tmpfs" {
		t.Errorf("scratch: %+v", v)
	}
	if web, _ := r.src.Container("shop-web-1"); web.Inspect["State"].(map[string]any)["Paused"] != false {
		t.Error("shop-web-1 is left paused on the source")
	}
	if !strings.Contains(reasons(res)["volume shop_data"], "shop-web-1 paused") {
		t.Errorf("shop_data: %q", reasons(res)["volume shop_data"])
	}
	web, ok := r.dst.Container("shop-web-1")
	if !ok {
		t.Fatal("no shop-web-1 in fev")
	}
	cfg := web.Inspect["Config"].(map[string]any)
	if _, ok := cfg["Hostname"]; ok {
		t.Errorf("the generated host name is kept: %v", cfg["Hostname"])
	}
	if web.Inspect["State"].(map[string]any)["Running"] != false {
		t.Error("shop-web-1 runs in fev before --start")
	}
	ep := web.Inspect["NetworkSettings"].(map[string]any)["Networks"].(map[string]any)["shop_default"].(map[string]any)
	if fmt.Sprint(ep["Aliases"]) != "[web]" || ep["IPAMConfig"] == nil {
		t.Errorf("shop-web-1's endpoint: %v", ep)
	}
	if _, ok := web.Files["data/inside"]; ok {
		t.Error("a file of a volume was copied as the container's own")
	}
	if web.Files["etc/nginx/conf.d/extra.conf"].Data != "server {}\n" || web.Files["var/cache/app/a"].Data != "cached" ||
		!web.Removed["/usr/share/nginx/html/index.html"] || len(web.Removed) != 1 {
		t.Errorf("shop-web-1's own files: %v removed %v", web.Files, web.Removed)
	}
	if hc := web.Inspect["HostConfig"].(map[string]any); hc["Runtime"] != nil {
		t.Errorf("the source's default runtime is kept: %v", hc["Runtime"])
	}
	db, _ := r.dst.Container("shop-db-1")
	var anon string
	for _, mt := range db.Inspect["Mounts"].([]any) {
		anon = mt.(map[string]any)["Name"].(string)
	}
	if av, _ := r.dst.Volume(anon); !anonName.MatchString(anon) || anon == anonVol || av.Files["PG_VERSION"].Data != "17\n" || av.Files["from-image"].Data != "" {
		t.Errorf("shop-db-1's anonymous volume %s: %+v", anon, av)
	}
	side, _ := r.dst.Container("sidecar")
	if hc := side.Inspect["HostConfig"].(map[string]any); hc["NetworkMode"] != "container:"+web.Inspect["Id"].(string) {
		t.Errorf("sidecar's network mode: %v", hc["NetworkMode"])
	}
	if b, _ := r.dst.Container("built"); b.Inspect["Config"].(map[string]any)["Hostname"] != "custom" {
		t.Error("a host name of the user's is dropped")
	}
	if _, ok := r.dst.Container("k8s_pod_x"); ok {
		t.Error("a Kubernetes pod's container was copied")
	}
	for _, n := range r.src.Names("containers") {
		if strings.HasPrefix(n, "fev-migrate-reader") {
			t.Errorf("a reader is left on the source: %s", n)
		}
	}
	if _, ok := r.src.Container("other-home-reader"); !ok {
		t.Error("another fev home's reader was removed")
	}
	for _, n := range r.dst.Names("containers") {
		if strings.HasSuffix(n, fillingSuffix) {
			t.Errorf("a half-made container: %s", n)
		}
	}
	if m.Record.Pending() {
		t.Errorf("the record: %+v", m.Record)
	}
	if len(res.Running) != 2 {
		t.Errorf("running: %v", res.Running)
	}

	again, err := r.migration(t, api.MigrateParams{}).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if again.Copied != 0 || again.Failed != 0 {
		for _, it := range again.Items {
			if it.Action == api.MigrateCopy || it.Action == api.MigrateFailed {
				t.Errorf("again: %+v", it)
			}
		}
	}
}

func TestWhatFevHoldsIsNeverTouchedAndARecordFindsReloadedImages(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.dst.AddVolume(fakeengine.Volume{Name: "shop_data", Files: map[string]fakeengine.File{"mine": {Data: "the user's"}}})
	r.dst.AddImage(fakeengine.Image{ID: "sha256:" + strings.Repeat("7", 64), Tags: []string{"nginx:alpine"}})
	r.dst.AddNetwork(map[string]any{"Name": "shop_default", "Driver": "bridge"})
	r.dst.AddContainer(container(90, "built", "x", "sha256:"+strings.Repeat("7", 64), false, nil, nil, nil, nil))
	r.src.AddImage(fakeengine.Image{ID: "sha256:" + strings.Repeat("8", 64), Tags: []string{"graph:1"}, LoadedAsNew: true})
	res, err := r.migration(t, api.MigrateParams{}).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, why := actions(res), reasons(res)
	for _, k := range []string{"volume shop_data", "network shop_default", "container built"} {
		if got[k] != api.MigrateSkipped || !strings.Contains(why[k], "no migration made") {
			t.Errorf("%s: %s %q", k, got[k], why[k])
		}
	}
	if v, _ := r.dst.Volume("shop_data"); v.Files["mine"].Data != "the user's" || len(v.Files) != 1 {
		t.Errorf("the user's volume changed: %+v", v)
	}
	if got["container shop-web-1"] != api.MigrateCopy || !strings.Contains(strings.Join(res.Warnings, "\n"), "shop-web-1 uses fev's own volume shop_data") {
		t.Errorf("shop-web-1 (its volume is the user's): %s %q", got["container shop-web-1"], res.Warnings)
	}
	if !strings.Contains(why["image nginx:alpine"], "nginx:alpine as another image") {
		t.Errorf("nginx: %q", why["image nginx:alpine"])
	}
	if mine := r.dst.Names("images"); !strings.Contains(strings.Join(mine, " "), "nginx:1.29") {
		t.Errorf("fev's images: %v", mine)
	}
	again, err := r.migration(t, api.MigrateParams{Kinds: []string{"images"}}).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if a := actions(again)["image graph:1"]; a != api.MigratePresent {
		t.Errorf("a reloaded image again: %s", a)
	}
}

func TestACutMigrationIsPutBackAndTheNextEndsAsAnUncutOne(t *testing.T) {
	r := newRig(t)
	stall := make(chan struct{})
	r.src.StallReads = stall
	ctx, cancel := context.WithCancel(context.Background())
	m := r.migration(t, api.MigrateParams{})
	done := make(chan error, 1)
	go func() {
		_, err := m.Run(ctx)
		done <- err
	}()
	select {
	case <-r.src.Stalled():
	case <-time.After(10 * time.Second):
		t.Fatal("the read did not begin")
	}
	rec, _ := LoadRecord(filepath.Join(r.home, "migrate"), "SRC-ENGINE-1")
	if len(rec.Readers) != 1 || rec.Socket != r.srcE.Host {
		t.Errorf("the record during the read: %+v", rec)
	}
	cancel()
	close(stall)
	if err := <-done; err == nil {
		t.Error("a cancelled migration ended with no error")
	}
	if cut, _ := LoadRecord(filepath.Join(r.home, "migrate"), "SRC-ENGINE-1"); len(cut.Images) == 0 {
		t.Errorf("the cut migration's images are not in its record: %+v", cut)
	}
	r.src.StallReads = nil
	rec.Save()
	again, err := r.migration(t, api.MigrateParams{}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if again.Failed != 0 {
		t.Errorf("again: %+v", again.Items)
	}
	for _, n := range r.src.Names("containers") {
		if strings.HasPrefix(n, "fev-migrate-reader") {
			t.Errorf("a reader is left on the source: %s", n)
		}
	}
	if web, _ := r.src.Container("shop-web-1"); web.Inspect["State"].(map[string]any)["Paused"] != false {
		t.Error("shop-web-1 is left paused")
	}
	clean := newRig(t)
	if _, err := clean.migration(t, api.MigrateParams{}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"images", "volumes", "networks"} {
		a, b := strings.Join(r.dst.Names(kind), " "), strings.Join(clean.dst.Names(kind), " ")
		if kind == "volumes" {
			a, b = named(r.dst.Names(kind)), named(clean.dst.Names(kind))
		}
		if a != b {
			t.Errorf("%s: %s, uncut %s", kind, a, b)
		}
	}
	if a, b := strings.Join(r.dst.Names("containers"), " "), strings.Join(clean.dst.Names("containers"), " "); a != b {
		t.Errorf("containers: %s, uncut %s", a, b)
	}
}

func named(vs []string) string {
	var out []string
	for _, v := range vs {
		if !anonName.MatchString(v) || v == anonFree {
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func TestADryRunMakesNothingAndTheFlagsChooseWhatIsCopied(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	res, err := r.migration(t, api.MigrateParams{DryRun: true}).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !res.DryRun || res.Copied == 0 {
		t.Errorf("%+v", res)
	}
	for _, kind := range []string{"images", "volumes", "networks", "containers"} {
		if n := r.dst.Names(kind); len(n) != 0 {
			t.Errorf("a dry run made %s: %v", kind, n)
		}
	}
	for _, c := range r.src.Calls {
		if !strings.HasPrefix(c, "GET ") {
			t.Errorf("a dry run called %s on the source", c)
		}
	}
	all, _ := r.migration(t, api.MigrateParams{DryRun: true, All: true}).Run(ctx)
	if a := actions(all); a["image docker/desktop-kubernetes:v1"] != api.MigrateCopy || a["container k8s_pod_x"] != api.MigrateCopy {
		t.Errorf("-a: %v", a)
	}
	if _, ok := actions(all)["container fev-migrate-reader-old"]; ok {
		t.Error("-a copies a reader")
	}
	only, _ := r.migration(t, api.MigrateParams{DryRun: true, Kinds: []string{"images"}}).Run(ctx)
	for _, it := range only.Items {
		if it.Kind != "image" {
			t.Errorf("images only: %+v", it)
		}
	}
	cs, _ := r.migration(t, api.MigrateParams{DryRun: true, Kinds: []string{"containers"}}).Run(ctx)
	a := actions(cs)
	if a["image nginx:alpine"] == "" && a["image nginx:1.29"] == "" || a["volume shop_data"] == "" || a["network shop_default"] == "" || a["volume scratch"] != "" {
		t.Errorf("containers with what they need: %v", a)
	}
}

func TestForceCopiesAgainAndStartLeavesAPortConflictStopped(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.migration(t, api.MigrateParams{}).Run(ctx); err != nil {
		t.Fatal(err)
	}
	r.src.AddVolume(fakeengine.Volume{Name: "shop_data", Files: map[string]fakeengine.File{"new": {Data: "changed on the source"}}})
	m := r.migration(t, api.MigrateParams{Force: true, Start: true})
	m.Hooks.PortConflict = func(_ context.Context, id string) (string, bool) {
		if c, _ := r.dst.Container(id); c.Inspect["Name"] == "/shop-web-1" {
			return "port 8080 on the Mac is in use by another program", true
		}
		return "", false
	}
	res, err := m.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := r.dst.Volume("shop_data"); v.Files["new"].Data != "changed on the source" {
		t.Errorf("-f: %+v", v)
	}
	if fmt.Sprint(res.Started) != "[shop-db-1]" || len(res.NotStarted) != 1 || res.NotStarted[0].Name != "shop-web-1" {
		t.Errorf("started %v, not %+v", res.Started, res.NotStarted)
	}
	if web, _ := r.dst.Container("shop-web-1"); web.Inspect["State"].(map[string]any)["Running"] != false {
		t.Error("shop-web-1 runs with its port taken")
	}
	if db, _ := r.dst.Container("shop-db-1"); db.Inspect["State"].(map[string]any)["Running"] != true {
		t.Error("shop-db-1 was not started")
	}
}

func TestTheTranslationTable(t *testing.T) {
	src := Obj{"Name": "srcvm", "DefaultRuntime": "runc"}
	c := Obj{"Id": cid(7), "Name": "/x",
		"Config": Obj{"Hostname": cid(7)[:12], "Domainname": "d", "Image": "alpine", "Labels": Obj{"a": "b"}},
		"HostConfig": Obj{"Runtime": "runc", "ContainerIDFile": "/tmp/id", "NetworkMode": "container:" + cid(1)[:12],
			"PidMode": "container:" + cid(2), "Links": []any{"/db:/x/database"},
			"VolumesFrom": []any{cid(1)[:12] + ":ro", cid(2), "byname:rw"}},
		"ImageManifestDescriptor": Obj{"platform": Obj{"os": "linux", "architecture": "amd64"}},
	}
	tr := translate(c, src, map[string]string{cid(1): "new1", cid(2): "new2"}, "alpine:3.20", "container:"+cid(7)+"@E")
	cfg, hc := tr.body, obj(tr.body["HostConfig"])
	if _, ok := cfg["Hostname"]; ok {
		t.Error("hostname kept")
	}
	if _, ok := cfg["Domainname"]; ok {
		t.Error("domain name kept beside container: networking")
	}
	if hc["Runtime"] != nil || hc["ContainerIDFile"] != nil {
		t.Errorf("%v", hc)
	}
	if hc["NetworkMode"] != "container:new1" || hc["PidMode"] != "container:new2" {
		t.Errorf("modes %v %v", hc["NetworkMode"], hc["PidMode"])
	}
	if fmt.Sprint(hc["VolumesFrom"]) != "[new1:ro new2 byname:rw]" {
		t.Errorf("volumes-from %v", hc["VolumesFrom"])
	}
	if fmt.Sprint(hc["Links"]) != "[db:database]" {
		t.Errorf("links %v", hc["Links"])
	}
	if l := obj(cfg["Labels"]); l["a"] != "b" || l[MarkLabel] != "container:"+cid(7)+"@E" || cfg["Image"] != "alpine:3.20" {
		t.Errorf("%v", cfg)
	}
	if tr.platform != "linux/amd64" || cfg["NetworkingConfig"] != nil {
		t.Errorf("platform %q, networking %v", tr.platform, cfg["NetworkingConfig"])
	}
	pod := Obj{"Id": cid(9), "Name": "/p", "Config": Obj{}, "HostConfig": Obj{"NetworkMode": "podman"},
		"NetworkSettings": Obj{"Networks": Obj{"podman": Obj{"Aliases": []any{"p"}}}}}
	tr = translate(pod, src, nil, "i", "m")
	if obj(tr.body["HostConfig"])["NetworkMode"] != "bridge" || obj(obj(tr.body["NetworkingConfig"])["EndpointsConfig"])["bridge"] == nil {
		t.Errorf("podman's network: %v", tr.body)
	}
	host := Obj{"Id": cid(8), "Name": "/h", "Config": Obj{"Hostname": "srcvm"}, "HostConfig": Obj{"NetworkMode": "host", "Runtime": "kata"}}
	tr = translate(host, src, nil, "i", "m")
	if _, ok := tr.body["Hostname"]; ok {
		t.Error("the source VM's host name kept under host networking")
	}
	if obj(tr.body["HostConfig"])["Runtime"] != "kata" {
		t.Error("a runtime the user chose is dropped")
	}
}

func TestOnlyCopiesTheMatchingObjectsAndWhatTheyNeed(t *testing.T) {
	r := newRig(t)
	res, err := r.migration(t, api.MigrateParams{Only: []string{"shop-db-*"}}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := actions(res)
	want := map[string]string{"container shop-db-1": api.MigrateCopy, "image postgres:17": api.MigrateCopy, "network shop_default": api.MigrateCopy}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %s", k, got[k])
		}
	}
	if len(got) != len(want) {
		t.Errorf("more than asked for: %v", got)
	}
	for _, c := range r.src.Calls {
		if strings.Contains(c, "shop-web-1") || strings.Contains(c, cid(1)) && strings.Contains(c, "pause") {
			t.Errorf("a container not asked for was touched: %s", c)
		}
	}
}

func TestAVolumeIsReadThroughTheArchiveAPIWhenTheReaderCannotRun(t *testing.T) {
	r := newRig(t)
	r.src.FailReaderStart = true
	res, err := r.migration(t, api.MigrateParams{Kinds: []string{"volumes"}, Only: []string{"shop_data"}}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if a := actions(res)["volume shop_data"]; a != api.MigrateCopy {
		t.Fatalf("shop_data: %s %q", a, reasons(res)["volume shop_data"])
	}
	v, _ := r.dst.Volume("shop_data")
	if f := v.Files["owned.txt"]; f.UID != 1234 || f.Data != "owned by 1234:5678\n" {
		t.Errorf("owned.txt: %+v", f)
	}
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "archive API") {
		t.Errorf("the loss is not said: %q", res.Warnings)
	}
	for _, n := range r.src.Names("containers") {
		if strings.HasPrefix(n, "fev-migrate-reader") {
			t.Errorf("a reader is left: %s", n)
		}
	}
}

func TestArchivesAreToldApartByTheirShape(t *testing.T) {
	tarOf := func(names ...string) []byte {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		for _, n := range names {
			if strings.HasSuffix(n, "/") || n == "." {
				tw.WriteHeader(&tar.Header{Name: n, Typeflag: tar.TypeDir, Mode: 0o755})
				continue
			}
			tw.WriteHeader(&tar.Header{Name: n, Typeflag: tar.TypeReg, Mode: 0o644, Size: 2})
			tw.Write([]byte("{}"))
		}
		tw.Close()
		return b.Bytes()
	}
	frame := func(meta string, body []byte) []byte {
		var b bytes.Buffer
		payload := append([]byte{0xcc, 0x1a, 0xb5, 0x07, 1, 0, 0, 0}, meta...)
		binary.Write(&b, binary.LittleEndian, uint32(0x184D2A5C))
		binary.Write(&b, binary.LittleEndian, uint32(len(payload)))
		b.Write(payload)
		zw, _ := zstd.NewWriter(&b)
		zw.Write(body)
		zw.Close()
		return b.Bytes()
	}
	for _, c := range []struct {
		name, shape, meta string
		data              []byte
	}{
		{"fev's", ShapeFev, "", tarOf("_fev/", "_fev/v1/", "_fev/v1/config.json", "rootfs/")},
		{"a machine of the other shape", ShapeMachineRecord, "_maker/v1/config.json", frame(`{"version":1,"record":{"name":"dev"}}`, tarOf(".", "_maker/v1/config.json", "rootfs/"))},
		{"one with its folders' entries", ShapeMachineRecord, "_maker/v1/config.json", tarOf(".", "_maker/", "_maker/v1/", "_maker/v1/config.json", "rootfs/")},
		{"a volume of the other shape", ShapeVolumeRoot, "", frame(`{"version":1,"name":"made-up"}`, tarOf(".", "a", "d/", "d/b"))},
		{"a plain tar", ShapeVolumeRoot, "", tarOf("a", "b")},
	} {
		a, err := OpenArchive(bytes.NewReader(c.data))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if a.Shape != c.shape || a.MetaEntry != c.meta {
			t.Errorf("%s: %s %q", c.name, a.Shape, a.MetaEntry)
		}
		if c.name == "a volume of the other shape" && (a.Name != "made-up" || a.Compression != "zstd") {
			t.Errorf("%s: %q %q", c.name, a.Name, a.Compression)
		}
		n := 0
		tr := tar.NewReader(a.Tar)
		for {
			if _, err := tr.Next(); err != nil {
				break
			}
			n++
		}
		if n < 2 {
			t.Errorf("%s: %d entries read back", c.name, n)
		}
		a.Close()
	}
	if _, err := OpenArchive(bytes.NewReader([]byte("no"))); err == nil {
		t.Error("two bytes taken as an archive")
	}
}

func TestAContainerLeftHalfMadeIsTakenAwayByTheNextMigration(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.dst.AddImage(fakeengine.Image{ID: alpineID, Tags: []string{"alpine:3.20"}})
	half := container(77, "built"+fillingSuffix, "alpine:3.20", alpineID, false, nil, nil, nil, nil)
	r.dst.AddContainer(half)
	rec, _ := LoadRecord(filepath.Join(r.home, "migrate"), "SRC-ENGINE-1")
	rec.Filling = []string{"built" + fillingSuffix}
	rec.Save()
	res, err := r.migration(t, api.MigrateParams{Only: []string{"built"}}).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r.dst.Container("built" + fillingSuffix); ok {
		t.Error("the half-made container is left")
	}
	if a := actions(res)["container built"]; a != api.MigrateCopy {
		t.Errorf("built: %s %q", a, reasons(res)["container built"])
	}
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "half made") {
		t.Errorf("the put-back is not said: %q", res.Warnings)
	}
}

func TestAReadCutShortFailsItsVolumeAndARefusedCapabilityIsSaid(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.src.CutReads = true
	res, err := r.migration(t, api.MigrateParams{Kinds: []string{"volumes"}, Only: []string{"shop_data"}}).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if a, why := actions(res)["volume shop_data"], reasons(res)["volume shop_data"]; a != api.MigrateFailed || !strings.Contains(why, "ended before its tar did") {
		t.Errorf("shop_data cut short: %s %q", a, why)
	}
	if v, ok := r.dst.Volume("shop_data"); ok {
		t.Errorf("fev holds a volume cut short: %+v", v)
	}
	r.src.CutReads, r.src.RefuseCaps = false, true
	res, err = r.migration(t, api.MigrateParams{Kinds: []string{"volumes"}, Only: []string{"shop_data"}}).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if a := actions(res)["volume shop_data"]; a != api.MigrateCopy {
		t.Errorf("shop_data without the capability: %s %q", a, reasons(res)["volume shop_data"])
	}
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "trusted.* extended attributes are not kept") {
		t.Errorf("the capability's refusal is not said: %q", res.Warnings)
	}
}

func TestAnAddedFolderHoldingAMountIsNotCopiedThroughIt(t *testing.T) {
	r := newRig(t)
	r.src.AddVolume(fakeengine.Volume{Name: "nest", Files: map[string]fakeengine.File{"inside": {Data: "the volume's"}}})
	c := container(20, "nested", "alpine:3.20", alpineID, false,
		[]any{map[string]any{"Type": "volume", "Name": "nest", "Destination": "/newdir/data"},
			map[string]any{"Type": "bind", "Source": "/Users/u/src", "Destination": "/work/src"}},
		nil, map[string]any{"Binds": []any{"nest:/newdir/data", "/Users/u/src:/work/src"}}, nil)
	c.Changes = map[string]int{"/newdir": 1, "/newdir/data": 1, "/newdir/data/inside": 1, "/newdir/own": 1,
		"/work": 1, "/work/src": 1, "/work/src/macfile": 1, "/plain": 1, "/plain/f": 1}
	c.Files = map[string]fakeengine.File{
		"newdir": {Dir: true, Mode: 0o750, UID: 7}, "newdir/data": {Dir: true, Mode: 0o755}, "newdir/data/inside": {Data: "the volume's"},
		"newdir/own": {Data: "own", Mode: 0o600}, "work": {Dir: true, Mode: 0o755}, "work/src": {Dir: true, Mode: 0o755},
		"work/src/macfile": {Data: "the Mac's"}, "plain": {Dir: true, Mode: 0o755}, "plain/f": {Data: "f"},
	}
	r.src.AddContainer(c)
	res, err := r.migration(t, api.MigrateParams{Only: []string{"nested"}}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if a := actions(res)["container nested"]; a != api.MigrateCopy {
		t.Fatalf("nested: %s %q", a, reasons(res)["container nested"])
	}
	got, _ := r.dst.Container("nested")
	if f := got.Files["newdir"]; !f.Dir || f.UID != 7 || f.Mode != 0o750 {
		t.Errorf("the folder holding the volume: %+v", f)
	}
	if got.Files["newdir/own"].Data != "own" || got.Files["plain/f"].Data != "f" || !got.Files["work"].Dir {
		t.Errorf("its own files: %v", got.Files)
	}
	for _, p := range []string{"newdir/data/inside", "newdir/data", "work/src/macfile", "work/src"} {
		if _, ok := got.Files[p]; ok {
			t.Errorf("%s was written through a mount", p)
		}
	}
	if v, _ := r.dst.Volume("nest"); v.Files["inside"].Data != "the volume's" {
		t.Errorf("the volume: %+v", v)
	}
}

func TestTheReadersOwnImageIsNamedInTheRecordAndTakenBack(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	bare := fakeengine.New("BARE-1", "bare", "aarch64")
	if err := bare.Serve(filepath.Join(r.home, "bare.sock")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bare.Close)
	bare.AddVolume(fakeengine.Volume{Name: "data", Files: map[string]fakeengine.File{"f": {Data: "x"}}})
	be, err := Dial(ctx, "unix://"+filepath.Join(r.home, "bare.sock"))
	if err != nil {
		t.Fatal(err)
	}
	run := func() *api.MigrateResult {
		t.Helper()
		m := r.migration(t, api.MigrateParams{Kinds: []string{"volumes"}})
		m.Src, m.Source.Socket = be, be.Host
		m.Record, _ = LoadRecord(filepath.Join(r.home, "migrate"), "BARE-1")
		res, err := m.Run(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	bare.FailLoad = 1
	res := run()
	if a, why := actions(res)["volume data"], reasons(res)["volume data"]; a != api.MigrateFailed || !strings.Contains(why, "load the reader's image") {
		t.Errorf("a refused load: %s %q", a, why)
	}
	rec, _ := LoadRecord(filepath.Join(r.home, "migrate"), "BARE-1")
	if len(rec.ReaderImages) != 1 {
		t.Errorf("the reader's image is not in the record before its load: %+v", rec)
	}
	bare.AddImage(fakeengine.Image{ID: "sha256:" + strings.Repeat("3", 64), Tags: []string{"fev-migrate-reader:left"},
		Labels: map[string]string{ReaderLabel: "reader", HomeLabel: HomeID(r.home)}})
	bare.AddImage(fakeengine.Image{ID: "sha256:" + strings.Repeat("4", 64), Tags: []string{"fev-migrate-reader:theirs"},
		Labels: map[string]string{ReaderLabel: "reader", HomeLabel: HomeID("/elsewhere")}})
	res = run()
	if a := actions(res)["volume data"]; a != api.MigrateCopy {
		t.Errorf("data: %s %q", a, reasons(res)["volume data"])
	}
	if v, _ := r.dst.Volume("data"); v.Files["f"].Data != "x" {
		t.Errorf("data in fev: %+v", v)
	}
	if got := strings.Join(bare.Names("images"), " "); got != "fev-migrate-reader:theirs" {
		t.Errorf("the source's images after: %q", got)
	}
	if rec, _ := LoadRecord(filepath.Join(r.home, "migrate"), "BARE-1"); rec.Pending() {
		t.Errorf("the record after: %+v", rec)
	}
}

func TestForceTakesWhatTheSourceMadeAgainUnderTheSameName(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.migration(t, api.MigrateParams{}).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.srcE.Delete(ctx, "/containers/built", nil); err != nil {
		t.Fatal(err)
	}
	r.src.AddContainer(container(30, "built", builtID, builtID, false, nil, nil, nil, map[string]any{"Hostname": "custom"}))
	newer := "sha256:" + strings.Repeat("6", 64)
	r.src.AddImage(fakeengine.Image{ID: newer, Size: 1 << 20})
	if err := r.srcE.PostJSON(ctx, "/images/"+newer+"/tag", url.Values{"repo": {"nginx"}, "tag": {"1.29"}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	r.dst.AddVolume(fakeengine.Volume{Name: "plugin-vol", Labels: map[string]string{MarkLabel: "volume:plugin-vol@OTHER-ENGINE"}})
	m := r.migration(t, api.MigrateParams{})
	m.Opt.Sources = map[string]string{"OTHER-ENGINE": "colima"}
	res, err := m.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, why := actions(res), reasons(res)
	if got["container built"] != api.MigratePresent || !strings.Contains(why["container built"], "made again since (-f copies this one)") {
		t.Errorf("built made again: %s %q", got["container built"], why["container built"])
	}
	if !strings.Contains(why["image nginx:1.29"], "-f moves the tag") {
		t.Errorf("nginx:1.29 moved on the source: %s %q", got["image nginx:1.29"], why["image nginx:1.29"])
	}
	if got["volume plugin-vol"] != api.MigrateSkipped || !strings.Contains(why["volume plugin-vol"], "a migration from colima made") {
		t.Errorf("another source's: %s %q", got["volume plugin-vol"], why["volume plugin-vol"])
	}
	res, err = r.migration(t, api.MigrateParams{Force: true}).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := actions(res)["container built"]; got != api.MigrateCopy {
		t.Errorf("built under -f: %s %q", got, reasons(res)["container built"])
	}
	if b, _ := r.dst.Container("built"); obj(b.Inspect["Config"])["Labels"].(map[string]any)[MarkLabel] != "container:"+cid(30)+"@SRC-ENGINE-1" {
		t.Errorf("built in fev is not the new one: %v", b.Inspect["Config"])
	}
	var have struct{ Id string }
	if err := r.dstE.GetJSON(ctx, "/images/nginx:1.29/json", nil, &have); err != nil || have.Id != newer {
		t.Errorf("nginx:1.29 in fev under -f: %q %v", have.Id, err)
	}
	if err := r.dstE.GetJSON(ctx, "/images/nginx:alpine/json", nil, &have); err != nil || have.Id != nginxID {
		t.Errorf("nginx:alpine in fev: %q %v", have.Id, err)
	}
}

func TestTheSourcesRuntimesTrustRootIsNotCopied(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	const root = "-----BEGIN CERTIFICATE-----\nPRODUCT ROOT\n-----END CERTIFICATE-----\n"
	const mine = "-----BEGIN CERTIFICATE-----\nTHE USER'S\n-----END CERTIFICATE-----\n"
	r.src.Injects = map[string]fakeengine.File{
		"usr/local/share/ca-certificates":               {Dir: true, Mode: 0o755},
		"usr/local/share/ca-certificates/prod-root.crt": {Data: root, Mode: 0o644},
		"etc/ssl/certs/prod-root.crt":                   {Data: root, Mode: 0o644},
	}
	r.src.Bundle, r.src.InjectRoot = "etc/ssl/certs/ca-certificates.crt", root
	caID := "sha256:" + strings.Repeat("5", 64)
	files := map[string]fakeengine.File{"etc": {Dir: true, Mode: 0o755}, "etc/ssl": {Dir: true, Mode: 0o755},
		"etc/ssl/certs": {Dir: true, Mode: 0o755}, "etc/ssl/certs/ca-certificates.crt": {Data: "PUBLIC\n", Mode: 0o644}}
	r.src.AddImage(fakeengine.Image{ID: caID, Tags: []string{"ca:1"}, Size: 1 << 20, Files: files})
	for i, n := range []string{"plain-ca", "own-ca"} {
		c := container(40+i, n, "ca:1", caID, false, nil, nil, nil, nil)
		for k, f := range files {
			c.Files[k] = f
		}
		r.src.AddContainer(c)
		if err := r.srcE.PostJSON(ctx, "/containers/"+n+"/start", nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	own, _ := r.src.Container("own-ca")
	own.Files["usr/local/share/ca-certificates/mine.crt"] = fakeengine.File{Data: mine, Mode: 0o644}
	own.Changes["/usr/local/share/ca-certificates/mine.crt"] = 1
	own.Files["etc/ssl/certs/ca-certificates.crt"] = fakeengine.File{Data: "PUBLIC\n" + mine + "\n" + root, Mode: 0o644}
	res, err := r.migration(t, api.MigrateParams{Only: []string{"*-ca"}}).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"plain-ca", "own-ca"} {
		if a, why := actions(res)["container "+n], reasons(res)["container "+n]; a != api.MigrateCopy || !strings.Contains(why, "the source's runtime puts in each container") {
			t.Errorf("%s: %s %q", n, a, why)
		}
	}
	plain, _ := r.dst.Container("plain-ca")
	if b := plain.Files["etc/ssl/certs/ca-certificates.crt"].Data; b != "PUBLIC\n" {
		t.Errorf("plain-ca's bundle: %q", b)
	}
	for _, p := range []string{"usr/local/share/ca-certificates/prod-root.crt", "etc/ssl/certs/prod-root.crt", "usr/local/share/ca-certificates"} {
		if _, ok := plain.Files[p]; ok {
			t.Errorf("plain-ca has the runtime's %s", p)
		}
	}
	mineC, _ := r.dst.Container("own-ca")
	if b := mineC.Files["etc/ssl/certs/ca-certificates.crt"].Data; b != "PUBLIC\n"+mine {
		t.Errorf("own-ca's bundle: %q", b)
	}
	if mineC.Files["usr/local/share/ca-certificates/mine.crt"].Data != mine || !mineC.Files["usr/local/share/ca-certificates"].Dir {
		t.Errorf("own-ca's own root: %v", mineC.Files)
	}
	if _, ok := mineC.Files["usr/local/share/ca-certificates/prod-root.crt"]; ok {
		t.Error("own-ca has the runtime's anchor")
	}
	for _, n := range r.src.Names("containers") {
		if strings.HasPrefix(n, "fev-migrate-reader") {
			t.Errorf("the probe is left on the source: %s", n)
		}
	}
}
