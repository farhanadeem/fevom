package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	api "fev/proto/daemon"
)

type Env struct {
	Home         string
	DockerHost   string
	DockerConfig string
	TmpDir       string
	Own          []string
	SystemSocket string
	Path         []string
}

type found struct {
	socket string
	how    []string
}

func candidates(env Env) []found {
	var own []string
	for _, o := range env.Own {
		if r, err := filepath.EvalSymlinks(o); err == nil {
			o = r
		}
		own = append(own, o)
	}
	byPath := map[string]*found{}
	var order []*found
	add := func(p, how string) {
		p = strings.TrimPrefix(p, "unix://")
		if !filepath.IsAbs(p) {
			return
		}
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		for _, o := range own {
			if p == o || strings.HasPrefix(p, o+"/") {
				return
			}
		}
		f := byPath[p]
		if f == nil {
			f = &found{socket: p}
			byPath[p] = f
			order = append(order, f)
		}
		for _, h := range f.how {
			if h == how {
				return
			}
		}
		f.how = append(f.how, how)
	}
	if strings.HasPrefix(env.DockerHost, "unix://") {
		add(env.DockerHost, "DOCKER_HOST")
	}
	cfg := env.DockerConfig
	if cfg == "" {
		cfg = filepath.Join(env.Home, ".docker")
	}
	metas, _ := filepath.Glob(filepath.Join(cfg, "contexts", "meta", "*", "meta.json"))
	sort.Strings(metas)
	for _, m := range metas {
		b, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		var meta struct {
			Name      string
			Endpoints map[string]struct{ Host string }
		}
		if json.Unmarshal(b, &meta) != nil {
			continue
		}
		sum := sha256.Sum256([]byte(meta.Name))
		if filepath.Base(filepath.Dir(m)) != hex.EncodeToString(sum[:]) {
			continue
		}
		if h := meta.Endpoints["docker"].Host; strings.HasPrefix(h, "unix://") {
			add(h, "context "+meta.Name)
		}
	}
	sys := env.SystemSocket
	if sys == "" {
		sys = "/var/run/docker.sock"
	}
	add(sys, "the system socket")
	for _, g := range []string{
		".docker/run/docker.sock",
		".colima/*/docker.sock",
		".config/colima/*/docker.sock",
		".rd/docker.sock",
		".local/share/containers/podman/machine/*/podman.sock",
		".local/share/containers/podman/machine/podman.sock",
		".lima/*/sock/docker.sock",
		".*/run/docker.sock",
	} {
		ms, _ := filepath.Glob(filepath.Join(env.Home, g))
		sort.Strings(ms)
		for _, m := range ms {
			add(m, "default socket")
		}
	}
	if env.TmpDir != "" {
		ms, _ := filepath.Glob(filepath.Join(env.TmpDir, "podman", "*-api.sock"))
		sort.Strings(ms)
		for _, m := range ms {
			add(m, "default socket")
		}
	}
	out := make([]found, 0, len(order))
	for _, f := range order {
		out = append(out, *f)
	}
	return out
}

func kindOf(home, sock string, how []string, osName string) string {
	j := " " + strings.Join(how, " ") + " "
	if r, err := filepath.EvalSymlinks(home); err == nil {
		home = r
	}
	rel, _ := filepath.Rel(home, sock)
	switch {
	case osName == "Docker Desktop" || strings.Contains(j, " context desktop-linux ") || rel == ".docker/run/docker.sock":
		return api.SourceDockerDesktop
	case strings.HasPrefix(rel, ".colima/") || strings.HasPrefix(rel, ".config/colima/") || strings.Contains(j, " context colima"):
		return api.SourceColima
	case rel == ".rd/docker.sock" || strings.Contains(j, " context rancher-desktop "):
		return api.SourceRancher
	case strings.HasSuffix(sock, "/podman.sock") || strings.HasSuffix(sock, "-api.sock"):
		return api.SourcePodman
	}
	return api.SourceOther
}

const probeTimeout = 3 * time.Second

func probe(ctx context.Context, env Env, f found) api.MigrateSource {
	s := api.MigrateSource{Socket: "unix://" + f.socket, Found: f.how, Kind: kindOf(env.Home, f.socket, f.how, "")}
	st, err := os.Stat(f.socket)
	switch {
	case err != nil:
		s.State = api.SourceMissing
		return s
	case st.Mode()&os.ModeSocket == 0:
		s.State, s.Error = api.SourceUnusable, "not a socket"
		return s
	}
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", f.socket)
	}}
	defer tr.CloseIdleConnections()
	cl := &http.Client{Transport: tr}
	get := func(p string, v any) error {
		req, _ := http.NewRequestWithContext(pctx, http.MethodGet, "http://docker"+p, nil)
		resp, err := cl.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s answered %s", p, resp.Status)
		}
		return json.NewDecoder(resp.Body).Decode(v)
	}
	var info struct {
		ID, OperatingSystem, Name, ServerVersion, Architecture string
		Containers, Images                                     int
	}
	if err := get("/info", &info); err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT) {
			s.State = api.SourceStopped
			s.CanStart = startCommand(env, s.Kind, f.socket) != nil
		} else {
			s.State, s.Error = api.SourceUnusable, err.Error()
		}
		return s
	}
	if info.ID == "" {
		s.State, s.Error = api.SourceUnusable, "it answers /info with no engine ID"
		return s
	}
	s.State = api.SourceRunning
	s.ID, s.OperatingSystem, s.Name, s.Version, s.Architecture = info.ID, info.OperatingSystem, info.Name, info.ServerVersion, info.Architecture
	s.Containers = info.Containers
	if k := kindOf(env.Home, f.socket, f.how, info.OperatingSystem); k != api.SourceOther {
		s.Kind = k
	}
	var images []struct{ RepoTags []string }
	if get("/images/json", &images) == nil {
		s.Images = len(images)
	} else {
		s.Images = info.Images
	}
	var vols struct{ Volumes []struct{} }
	if get("/volumes", &vols) == nil {
		s.Volumes = len(vols.Volumes)
	}
	var nets []struct{ Name, Scope string }
	if get("/networks", &nets) == nil {
		for _, n := range nets {
			if !builtinNetworks[n.Name] && n.Scope != "swarm" && n.Name != "docker_gwbridge" {
				s.Networks++
			}
		}
	}
	return s
}

func Sources(ctx context.Context, env Env) []api.MigrateSource {
	var out []api.MigrateSource
	for _, f := range candidates(env) {
		s := probe(ctx, env, f)
		if s.State == api.SourceMissing && len(f.how) == 1 && f.how[0] == "the system socket" {
			continue
		}
		out = append(out, s)
	}
	return out
}

func Resolve(ctx context.Context, env Env, name string) (api.MigrateSource, error) {
	if strings.HasPrefix(name, "tcp://") {
		return api.MigrateSource{Socket: name, Found: []string{"--from"}, Kind: api.SourceOther, State: api.SourceRunning}, nil
	}
	if strings.HasPrefix(name, "unix://") || strings.HasPrefix(name, "/") {
		p := strings.TrimPrefix(name, "unix://")
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		for _, f := range candidates(env) {
			if f.socket == p {
				return probe(ctx, env, f), nil
			}
		}
		for _, o := range env.Own {
			if r, err := filepath.EvalSymlinks(o); err == nil && (p == r || strings.HasPrefix(p, r+"/")) {
				return api.MigrateSource{}, fmt.Errorf("%s is fev's own engine", name)
			}
		}
		return probe(ctx, env, found{socket: p, how: []string{"--from"}}), nil
	}
	all := Sources(ctx, env)
	var match []api.MigrateSource
	for _, s := range all {
		ok := s.ID == name || s.Kind == name
		for _, h := range s.Found {
			if h == "context "+name {
				ok = true
			}
		}
		if ok {
			match = append(match, s)
		}
	}
	if one, ok := OneOfKind(match); ok {
		return one, nil
	}
	switch len(match) {
	case 0:
		return api.MigrateSource{}, fmt.Errorf("no source %q: name an engine's ID, a socket, a Docker context or one of %s, %s, %s, %s",
			name, api.SourceDockerDesktop, api.SourceColima, api.SourceRancher, api.SourcePodman)
	}
	var socks []string
	for _, m := range match {
		socks = append(socks, m.Socket)
	}
	return api.MigrateSource{}, fmt.Errorf("%q names more than one source: %s", name, strings.Join(socks, ", "))
}

func OneOfKind(sources []api.MigrateSource) (api.MigrateSource, bool) {
	if len(sources) == 1 {
		return sources[0], true
	}
	var running []api.MigrateSource
	for _, s := range sources {
		if s.State == api.SourceRunning {
			running = append(running, s)
		}
	}
	if len(running) == 1 {
		return running[0], true
	}
	return api.MigrateSource{}, false
}

func startCommand(env Env, kind, sock string) []string {
	look := func(name string) string {
		for _, d := range env.Path {
			p := filepath.Join(d, name)
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
				return p
			}
		}
		p, _ := exec.LookPath(name)
		return p
	}
	switch kind {
	case api.SourceDockerDesktop:
		if open := look("open"); open != "" {
			return []string{open, "-b", "com.docker.docker"}
		}
	case api.SourceColima:
		profile := filepath.Base(filepath.Dir(sock))
		if c := look("colima"); c != "" {
			return []string{c, "start", "--profile", profile}
		}
	case api.SourceRancher:
		if c := look("rdctl"); c != "" {
			return []string{c, "start"}
		}
	case api.SourcePodman:
		if c := look("podman"); c != "" {
			return append([]string{c, "machine", "start"}, podmanMachine(sock)...)
		}
	}
	return nil
}

var podmanProviders = map[string]bool{"qemu": true, "applehv": true, "libkrun": true, "hyperv": true, "wsl": true}

func podmanMachine(sock string) []string {
	if n, ok := strings.CutSuffix(filepath.Base(sock), "-api.sock"); ok && n != "" {
		return []string{n}
	}
	if filepath.Base(sock) == "podman.sock" {
		if d := filepath.Base(filepath.Dir(sock)); d != "machine" && !podmanProviders[d] {
			return []string{d}
		}
	}
	return nil
}

func stopCommand(env Env, kind, sock string) []string {
	look := func(name string) string {
		for _, d := range env.Path {
			p := filepath.Join(d, name)
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
				return p
			}
		}
		p, _ := exec.LookPath(name)
		return p
	}
	switch kind {
	case api.SourceDockerDesktop:
		if p := filepath.Join(env.Home, ".docker", "cli-plugins", "docker-desktop"); fileExec(p) {
			return []string{p, "desktop", "stop"}
		}
		if o := look("osascript"); o != "" {
			return []string{o, "-e", `tell application id "com.docker.docker" to quit`}
		}
	case api.SourceColima:
		if c := look("colima"); c != "" {
			return []string{c, "stop", "--profile", filepath.Base(filepath.Dir(sock))}
		}
	case api.SourceRancher:
		if c := look("rdctl"); c != "" {
			return []string{c, "shutdown"}
		}
	case api.SourcePodman:
		if c := look("podman"); c != "" {
			return append([]string{c, "machine", "stop"}, podmanMachine(sock)...)
		}
	}
	return nil
}

func fileExec(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0
}

const stopWait = 60 * time.Second

func Stop(ctx context.Context, env Env, s api.MigrateSource, say func(string)) error {
	sock := strings.TrimPrefix(s.Socket, "unix://")
	argv := stopCommand(env, s.Kind, sock)
	if argv == nil {
		return fmt.Errorf("fev does not know how to stop the engine at %s", s.Socket)
	}
	say(strings.Join(argv, " "))
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %v: %s", strings.Join(argv, " "), err, strings.TrimSpace(clip(string(out), 400)))
	}
	wctx, cancel := context.WithTimeout(ctx, stopWait)
	defer cancel()
	for {
		pctx, pcancel := context.WithTimeout(wctx, probeTimeout)
		e, err := Dial(pctx, s.Socket)
		pcancel()
		if err != nil {
			return nil
		}
		e.Close()
		select {
		case <-wctx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("its engine still answers at %s %s after %s", s.Socket, stopWait, strings.Join(argv, " "))
		case <-time.After(pollEvery):
		}
	}
}

const startWait = 120 * time.Second

var pollEvery = time.Second

func Start(ctx context.Context, env Env, s api.MigrateSource, say func(string)) error {
	sock := strings.TrimPrefix(s.Socket, "unix://")
	argv := startCommand(env, s.Kind, sock)
	if argv == nil {
		return fmt.Errorf("fev does not know how to start the engine at %s: start it, then copy", s.Socket)
	}
	say(strings.Join(argv, " "))
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %v: %s", strings.Join(argv, " "), err, strings.TrimSpace(clip(string(out), 400)))
	}
	say("waiting for its engine at " + s.Socket)
	wctx, cancel := context.WithTimeout(ctx, startWait)
	defer cancel()
	for {
		if e, err := Dial(wctx, s.Socket); err == nil {
			e.Close()
			return nil
		}
		select {
		case <-wctx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("its engine did not answer at %s within %s of %s", s.Socket, startWait, strings.Join(argv, " "))
		case <-time.After(pollEvery):
		}
	}
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
