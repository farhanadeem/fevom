package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fev/host/migrate/fakeengine"
	api "fev/proto/daemon"
)

func scratchHome(t *testing.T) (Env, map[string]*fakeengine.Engine) {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "fms")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	home, _ = filepath.EvalSymlinks(home)
	engines := map[string]*fakeengine.Engine{}
	serve := func(rel, id, osName string) string {
		p := filepath.Join(home, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		e := fakeengine.New(id, "vm-"+id, "aarch64")
		e.OS = osName
		if err := e.Serve(p); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(e.Close)
		engines[rel] = e
		return p
	}
	dd := serve(".docker/run/docker.sock", "DD-1", "Docker Desktop")
	serve(".colima/default/docker.sock", "COLIMA-1", "Ubuntu 24.04 LTS")
	other := serve(".someproduct/run/docker.sock", "OTHER-1", "SomeProduct")
	own := serve(".fevhome/run/docker.sock", "FEV-1", "fev")
	stopped := filepath.Join(home, ".colima/work/docker.sock")
	os.MkdirAll(filepath.Dir(stopped), 0o755)
	l, err := net.Listen("unix", stopped)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	cfg := filepath.Join(home, ".docker")
	ctxs := map[string]string{"desktop-linux": "unix://" + dd, "colima-work": "unix://" + stopped, "fev": "unix://" + own,
		"gone": "unix://" + filepath.Join(home, ".rd/docker.sock"), "remote": "ssh://me@box"}
	for name, host := range ctxs {
		sum := sha256.Sum256([]byte(name))
		d := filepath.Join(cfg, "contexts", "meta", hex.EncodeToString(sum[:]))
		os.MkdirAll(d, 0o755)
		b, _ := json.Marshal(map[string]any{"Name": name, "Endpoints": map[string]any{"docker": map[string]any{"Host": host}}})
		os.WriteFile(filepath.Join(d, "meta.json"), b, 0o644)
	}
	sys := filepath.Join(home, "var-run-docker.sock")
	os.Symlink(other, sys)
	bin := filepath.Join(home, "bin")
	os.MkdirAll(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "colima"), []byte("#!/bin/sh\necho \"$@\" > \"$(dirname \"$0\")/colima.args\"\n"), 0o755)
	return Env{Home: home, Own: []string{filepath.Join(home, ".fevhome")}, SystemSocket: sys, Path: []string{bin}}, engines
}

func TestSourcesAreFoundNamedByTheirOwnAnswerAndFevsOwnIsLeftOut(t *testing.T) {
	env, _ := scratchHome(t)
	got := map[string]api.MigrateSource{}
	for _, s := range Sources(context.Background(), env) {
		rel, _ := filepath.Rel(env.Home, strings.TrimPrefix(s.Socket, "unix://"))
		got[rel] = s
	}
	dd := got[".docker/run/docker.sock"]
	if dd.State != api.SourceRunning || dd.Kind != api.SourceDockerDesktop || dd.ID != "DD-1" || dd.OperatingSystem != "Docker Desktop" ||
		strings.Join(dd.Found, ",") != "context desktop-linux,default socket" {
		t.Errorf("Docker Desktop: %+v", dd)
	}
	if c := got[".colima/default/docker.sock"]; c.State != api.SourceRunning || c.Kind != api.SourceColima {
		t.Errorf("Colima: %+v", c)
	}
	if c := got[".colima/work/docker.sock"]; c.State != api.SourceStopped || c.Kind != api.SourceColima || !c.CanStart || c.ID != "" {
		t.Errorf("the stopped profile: %+v", c)
	}
	o := got[".someproduct/run/docker.sock"]
	if o.State != api.SourceRunning || o.Kind != api.SourceOther || o.OperatingSystem != "SomeProduct" ||
		strings.Join(o.Found, ",") != "the system socket,default socket" {
		t.Errorf("another product: %+v", o)
	}
	if r := got[".rd/docker.sock"]; r.State != api.SourceMissing || r.Kind != api.SourceRancher {
		t.Errorf("Rancher Desktop's context with no socket: %+v", r)
	}
	for rel := range got {
		if strings.HasPrefix(rel, ".fevhome") {
			t.Errorf("fev's own engine is a source: %s", rel)
		}
	}
	if len(got) != 5 {
		t.Errorf("%d sources: %v", len(got), got)
	}
}

func TestASourceIsResolvedByWhatNamesIt(t *testing.T) {
	env, _ := scratchHome(t)
	ctx := context.Background()
	for name, want := range map[string]string{"DD-1": "DD-1", "desktop-linux": "DD-1", api.SourceDockerDesktop: "DD-1",
		"unix://" + filepath.Join(env.Home, ".someproduct/run/docker.sock"): "OTHER-1", filepath.Join(env.Home, ".colima/default/docker.sock"): "COLIMA-1"} {
		s, err := Resolve(ctx, env, name)
		if err != nil || s.ID != want {
			t.Errorf("%s: %+v %v", name, s, err)
		}
	}
	if s, err := Resolve(ctx, env, api.SourceColima); err != nil || s.ID != "COLIMA-1" {
		t.Errorf("colima (one profile of two running): %+v %v", s, err)
	}
	third := fakeengine.New("COLIMA-3", "dev", "aarch64")
	os.MkdirAll(filepath.Join(env.Home, ".colima/dev"), 0o755)
	if err := third.Serve(filepath.Join(env.Home, ".colima/dev/docker.sock")); err != nil {
		t.Fatal(err)
	}
	defer third.Close()
	if _, err := Resolve(ctx, env, api.SourceColima); err == nil || !strings.Contains(err.Error(), "more than one") {
		t.Errorf("colima (two profiles running): %v", err)
	}
	if _, err := Resolve(ctx, env, filepath.Join(env.Home, ".fevhome/run/docker.sock")); err == nil || !strings.Contains(err.Error(), "fev's own") {
		t.Errorf("fev's own: %v", err)
	}
	if _, err := Resolve(ctx, env, "nosuch"); err == nil {
		t.Error("nosuch resolved")
	}
}

func TestAStoppedSourceIsStartedByItsOwnCommand(t *testing.T) {
	env, _ := scratchHome(t)
	sock := filepath.Join(env.Home, ".colima/work/docker.sock")
	s, err := Resolve(context.Background(), env, sock)
	if err != nil || s.State != api.SourceStopped {
		t.Fatalf("%+v %v", s, err)
	}
	go func() {
		args := filepath.Join(env.Path[0], "colima.args")
		for i := 0; i < 100; i++ {
			if _, err := os.Stat(args); err == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		os.Remove(sock)
		e := fakeengine.New("COLIMA-2", "work", "aarch64")
		e.Serve(sock)
		t.Cleanup(e.Close)
	}()
	var said []string
	if err := Start(context.Background(), env, s, func(m string) { said = append(said, m) }); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(env.Path[0], "colima.args"))
	if strings.TrimSpace(string(b)) != "start --profile work" || len(said) != 2 {
		t.Errorf("colima %q; said %q", b, said)
	}
	if c := startCommand(env, api.SourceDockerDesktop, ""); len(c) != 3 || c[1] != "-b" || c[2] != "com.docker.docker" {
		t.Errorf("Docker Desktop's start: %v", c)
	}
	os.WriteFile(filepath.Join(env.Path[0], "colima"), []byte("#!/bin/sh\necho \"$@\" > \"$(dirname \"$0\")/colima.args\"\n"), 0o755)
	started, _ := Resolve(context.Background(), env, sock)
	go func() {
		args := filepath.Join(env.Path[0], "colima.args")
		for i := 0; i < 100; i++ {
			if b, _ := os.ReadFile(args); strings.HasPrefix(string(b), "stop") {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		os.Remove(sock)
	}()
	if err := Stop(context.Background(), env, started, func(string) {}); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(env.Path[0], "colima.args"))
	if strings.TrimSpace(string(b)) != "stop --profile work" {
		t.Errorf("colima %q", b)
	}
}

func TestEachKindIsStartedAndStoppedByItsOwnCommand(t *testing.T) {
	pollEvery = 50 * time.Millisecond
	t.Cleanup(func() { pollEvery = time.Second })
	env, engines := scratchHome(t)
	env.TmpDir = filepath.Join(env.Home, "tmpdir")
	bin := env.Path[0]
	standIn := func(p, args string) {
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("#!/bin/sh\necho \"$@\" > \""+args+"\"\n"), 0o755)
	}
	standIn(filepath.Join(bin, "rdctl"), filepath.Join(bin, "rdctl.args"))
	standIn(filepath.Join(bin, "podman"), filepath.Join(bin, "podman.args"))
	standIn(filepath.Join(env.Home, ".docker/cli-plugins/docker-desktop"), filepath.Join(bin, "docker-desktop.args"))
	when := func(prog, prefix string, then func()) {
		go func() {
			for i := 0; i < 200; i++ {
				if b, _ := os.ReadFile(filepath.Join(bin, prog+".args")); strings.HasPrefix(string(b), prefix) {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			then()
		}()
	}
	args := func(prog string) string {
		b, _ := os.ReadFile(filepath.Join(bin, prog+".args"))
		os.Remove(filepath.Join(bin, prog+".args"))
		return strings.TrimSpace(string(b))
	}
	ctx := context.Background()
	for _, c := range []struct{ rel, kind, prog, start, stop string }{
		{".rd/docker.sock", api.SourceRancher, "rdctl", "start", "shutdown"},
		{".local/share/containers/podman/machine/qemu/podman.sock", api.SourcePodman, "podman", "machine start", "machine stop"},
		{".local/share/containers/podman/machine/dev/podman.sock", api.SourcePodman, "podman", "machine start dev", "machine stop dev"},
		{"tmpdir/podman/work-api.sock", api.SourcePodman, "podman", "machine start work", "machine stop work"},
		{".docker/run/docker.sock", api.SourceDockerDesktop, "docker-desktop", "", "desktop stop"},
	} {
		sock := filepath.Join(env.Home, c.rel)
		e := engines[c.rel]
		if c.start != "" {
			os.MkdirAll(filepath.Dir(sock), 0o755)
			l, err := net.Listen("unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			l.(*net.UnixListener).SetUnlinkOnClose(false)
			l.Close()
			s, err := Resolve(ctx, env, sock)
			if err != nil || s.State != api.SourceStopped || s.Kind != c.kind || !s.CanStart {
				t.Fatalf("%s stopped: %+v %v", c.rel, s, err)
			}
			e = fakeengine.New("ENGINE-"+c.prog, c.prog, "aarch64")
			when(c.prog, strings.Fields(c.start)[0], func() {
				os.Remove(sock)
				e.Serve(sock)
			})
			if err := Start(ctx, env, s, func(string) {}); err != nil {
				t.Fatalf("%s: %v", c.rel, err)
			}
			if got := args(c.prog); got != c.start {
				t.Errorf("%s started with %q, want %q", c.rel, got, c.start)
			}
		}
		running := false
		for _, s := range Sources(ctx, env) {
			if s.Socket == "unix://"+sock && s.State == api.SourceRunning && s.Kind == c.kind {
				running = true
			}
		}
		if !running {
			t.Fatalf("%s is not found running as %s: %+v", c.rel, c.kind, Sources(ctx, env))
		}
		s, _ := Resolve(ctx, env, sock)
		when(c.prog, strings.Fields(c.stop)[0], e.Close)
		if err := Stop(ctx, env, s, func(string) {}); err != nil {
			t.Fatalf("%s: %v", c.rel, err)
		}
		if got := args(c.prog); got != c.stop {
			t.Errorf("%s stopped with %q, want %q", c.rel, got, c.stop)
		}
	}
}

func TestFevStartedASourceOnlyUntilItIsStartedAgain(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "fmt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "docker.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	r := &Record{Started: SocketStamp("unix://" + sock)}
	if r.Started == "" || !r.StartedByFev("unix://"+sock) {
		t.Fatalf("the start fev made: %+v", r)
	}
	l.Close()
	if l, err = net.Listen("unix", sock); err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if r.StartedByFev("unix://" + sock) {
		t.Error("a later start of the source is taken as fev's")
	}
	if r.StartedByFev("tcp://127.0.0.1:2375") || SocketStamp("unix:///nonexistent") != "" {
		t.Error("a stamp of no socket file")
	}
}
