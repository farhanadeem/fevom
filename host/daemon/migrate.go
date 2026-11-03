package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"fev/host/migrate"
	"fev/proto/agent"
	api "fev/proto/daemon"
	"fev/proto/jsonrpc"
)

type MigrateOptions struct {
	Env          func() migrate.Env
	Readers      string
	Forwards     func() []api.Forward
	DockerSocket string
	ReaderPrefix string
}

type migrating struct {
	mu      sync.Mutex
	busy    string
	putting chan struct{}
}

func (g *migrating) take(what string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.busy != "" {
		return jsonrpc.Errorf(api.CodeFailed, "%s runs; one at a time", g.busy)
	}
	g.busy = what
	return nil
}

func (g *migrating) waitPutBack(ctx context.Context) {
	g.mu.Lock()
	ch := g.putting
	g.mu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		case <-ctx.Done():
		}
	}
}

func (g *migrating) putBack() (func(), bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.busy != "" || g.putting != nil {
		return nil, false
	}
	ch := make(chan struct{})
	g.putting = ch
	return func() {
		g.mu.Lock()
		g.putting = nil
		g.mu.Unlock()
		close(ch)
	}, true
}

func (g *migrating) done() {
	g.mu.Lock()
	g.busy = ""
	g.mu.Unlock()
}

func (m *Machines) migrateDir() string { return filepath.Join(m.host.Layout().Home, "migrate") }

func (m *Machines) migrateHome() string { return migrate.HomeID(m.host.Layout().Home) }

func (m *Machines) sourceNames() map[string]string {
	recs, _ := migrate.Records(m.migrateDir())
	out := map[string]string{}
	for _, r := range recs {
		if r.Name != "" {
			out[r.Engine] = r.Name
		}
	}
	return out
}

func (m *Machines) migrateEnv() migrate.Env {
	if m.Migrate.Env == nil {
		return migrate.Env{Home: "/nonexistent", SystemSocket: "/nonexistent", Own: []string{m.host.Layout().Home}}
	}
	env := m.Migrate.Env()
	env.Own = append(env.Own, m.host.Layout().Home)
	return env
}

func (m *Machines) migrateSources(ctx context.Context, _ json.RawMessage) (any, error) {
	sources := migrate.Sources(ctx, m.migrateEnv())
	go m.migratePutBack(sources)
	if sources == nil {
		sources = []api.MigrateSource{}
	}
	return api.MigrateSources{Sources: sources}, nil
}

func (m *Machines) migratePutBack(sources []api.MigrateSource) {
	end, ok := m.migrating.putBack()
	if !ok {
		return
	}
	defer end()
	recs, err := migrate.Records(m.migrateDir())
	if err != nil || len(recs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, r := range recs {
		if !r.Pending() {
			continue
		}
		running := sources == nil
		for _, s := range sources {
			if s.ID == r.Engine && s.State == api.SourceRunning {
				running = true
			}
		}
		if !running {
			continue
		}
		src, err := migrate.Dial(ctx, r.Socket)
		if err != nil {
			continue
		}
		if info, err := src.Info(ctx); err != nil || info["ID"] != r.Engine {
			src.Close()
			continue
		}
		done, err := r.PutBack(ctx, src, nil, m.migrateHome())
		src.Close()
		for _, d := range done {
			m.log.Info("migrate: put back", "source", r.Socket, "what", d)
		}
		if err != nil {
			m.log.Warn("migrate: what a cut migration left could not all be put back; the next migration from the source tries again", "source", r.Socket, "err", err)
		}
	}
}

func (m *Machines) migrateStartSource(ctx context.Context, params json.RawMessage) (any, error) {
	p, err := jsonrpc.Bind[api.MigrateSourceParams](params)
	if err != nil {
		return nil, err
	}
	env := m.migrateEnv()
	s, err := migrate.Resolve(ctx, env, p.Source)
	if err != nil {
		return nil, jsonrpc.Errorf(api.CodeFailed, "%v", err)
	}
	switch {
	case s.State == api.SourceRunning:
		return nil, jsonrpc.Errorf(api.CodeFailed, "the engine at %s runs already", s.Socket)
	case !s.CanStart:
		return nil, jsonrpc.Errorf(api.CodeFailed, "fev does not know how to start the engine at %s (%s): start it, then copy", s.Socket, s.State)
	}
	if err := m.migrating.take("a start of " + s.Socket); err != nil {
		return nil, err
	}
	return m.ops.Start(ctx, api.MethodMigrateStartSource, s.Socket, api.MigratePhaseSource, func(op *Operation) {
		defer m.migrating.done()
		octx := op.Context()
		m.migrating.waitPutBack(octx)
		err := migrate.Start(octx, env, s, func(note string) { op.ProgressNote(api.MigratePhaseSource, note) })
		if err != nil {
			op.Fail(err)
			return
		}
		started, err := migrate.Resolve(octx, env, s.Socket)
		if err != nil || started.State != api.SourceRunning {
			op.Fail(fmt.Errorf("the engine at %s does not answer after its start", s.Socket))
			return
		}
		if rec, err := migrate.LoadRecord(m.migrateDir(), started.ID); err == nil {
			rec.Socket, rec.Started = started.Socket, migrate.SocketStamp(started.Socket)
			if err := rec.Save(); err != nil {
				m.log.Warn("migrate: the record", "err", err)
			}
		}
		m.log.Info("migrate: started a source", "source", s.Socket, "kind", s.Kind)
		op.Done(started)
	}), nil
}

func (m *Machines) migrateStopSource(ctx context.Context, params json.RawMessage) (any, error) {
	p, err := jsonrpc.Bind[api.MigrateSourceParams](params)
	if err != nil {
		return nil, err
	}
	env := m.migrateEnv()
	s, err := migrate.Resolve(ctx, env, p.Source)
	if err != nil {
		return nil, jsonrpc.Errorf(api.CodeFailed, "%v", err)
	}
	if s.State != api.SourceRunning {
		return nil, jsonrpc.Errorf(api.CodeFailed, "the engine at %s is not running", s.Socket)
	}
	if err := m.migrating.take("a stop of " + s.Socket); err != nil {
		return nil, err
	}
	rec, err := migrate.LoadRecord(m.migrateDir(), s.ID)
	if err != nil {
		m.migrating.done()
		return nil, jsonrpc.Errorf(api.CodeFailed, "%v", err)
	}
	if !rec.StartedByFev(s.Socket) {
		m.migrating.done()
		return nil, jsonrpc.Errorf(api.CodeFailed, "fev did not start the engine at %s: it is left to whoever did", s.Socket)
	}
	return m.ops.Start(ctx, api.MethodMigrateStopSource, s.Socket, api.MigratePhaseSource, func(op *Operation) {
		defer m.migrating.done()
		m.migrating.waitPutBack(op.Context())
		if err := migrate.Stop(op.Context(), env, s, func(note string) { op.ProgressNote(api.MigratePhaseSource, note) }); err != nil {
			op.Fail(err)
			return
		}
		rec.Started = ""
		if err := rec.Save(); err != nil {
			m.log.Warn("migrate: the record", "err", err)
		}
		m.log.Info("migrate: stopped a source fev started", "source", s.Socket, "kind", s.Kind)
		s.State = api.SourceStopped
		s.ID, s.Containers, s.Images, s.Volumes, s.Networks = "", 0, 0, 0, 0
		op.Done(s)
	}), nil
}

func (m *Machines) dockerMigrate(ctx context.Context, params json.RawMessage) (any, error) {
	p, err := jsonrpc.Bind[api.MigrateParams](params)
	if err != nil {
		return nil, err
	}
	if p.Source == "" {
		return nil, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "name the source: its ID, socket or Docker context")
	}
	for _, k := range p.Kinds {
		switch k {
		case "networks", "images", "volumes", "containers":
		default:
			return nil, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "kinds: %q is not one of networks, images, volumes and containers", k)
		}
	}
	s, err := migrate.Resolve(ctx, m.migrateEnv(), p.Source)
	if err != nil {
		return nil, jsonrpc.Errorf(api.CodeFailed, "%v", err)
	}
	switch s.State {
	case api.SourceRunning:
	case api.SourceStopped:
		hint := "start it, then copy"
		if s.CanStart {
			hint = "fev starts it when asked (fev docker migrate asks; migrate.start_source)"
		}
		return nil, jsonrpc.Errorf(api.CodeFailed, "the engine at %s is not running: %s", s.Socket, hint)
	default:
		return nil, jsonrpc.Errorf(api.CodeFailed, "the engine at %s cannot be copied from: %s %s", s.Socket, s.State, s.Error)
	}
	if err := m.migrating.take("a migration from " + s.Socket); err != nil {
		return nil, err
	}
	return m.ops.Start(ctx, api.MethodDockerMigrate, s.Socket, api.MigratePhaseSource, func(op *Operation) {
		defer m.migrating.done()
		m.migrating.waitPutBack(op.Context())
		r, err := m.runMigration(op, s, p)
		if err != nil {
			op.Fail(err)
			return
		}
		op.Done(r)
	}), nil
}

func (m *Machines) runMigration(op *Operation, s api.MigrateSource, p api.MigrateParams) (*api.MigrateResult, error) {
	ctx := op.Context()
	src, err := migrate.Dial(ctx, s.Socket)
	if err != nil {
		return nil, fmt.Errorf("the source at %s: %w", s.Socket, err)
	}
	defer src.Close()
	info, err := src.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("the source: %w", err)
	}
	id, _ := info["ID"].(string)
	if id == "" {
		return nil, fmt.Errorf("the engine at %s gives no ID", s.Socket)
	}
	s.ID = id
	rec, err := migrate.LoadRecord(m.migrateDir(), id)
	if err != nil {
		return nil, err
	}
	op.ProgressNote(api.MigratePhaseSource, "fev's engine")
	if _, err := m.engineGuest(ctx); err != nil {
		return nil, err
	}
	sock := m.Migrate.DockerSocket
	if sock == "" {
		sock = filepath.Join(m.host.Layout().RunDir(), "docker.sock")
	}
	dst, err := migrate.Dial(ctx, "unix://"+sock)
	if err != nil {
		return nil, fmt.Errorf("fev's engine: %w", err)
	}
	defer dst.Close()
	mig := &migrate.Migration{Src: src, Dst: dst, Source: s, Record: rec, Sink: &migrateSink{m: m},
		Opt: migrate.Options{MigrateParams: p, Readers: m.migrateReader, ReaderPrefix: m.Migrate.ReaderPrefix,
			Home: m.migrateHome(), Sources: m.sourceNames()}}
	mig.Hooks.Phase = func(phase, note string) { op.ProgressNote(phase, note) }
	mig.Hooks.Bytes = func(phase, note string, done, total int64) { op.Progress(phase, done, total) }
	mig.Hooks.Item = func(phase string, it api.MigrateItem) { op.Item(phase, it) }
	if m.Migrate.Forwards != nil {
		mig.Hooks.PortConflict = m.portConflict
	}
	t0 := time.Now()
	r, err := mig.Run(ctx)
	if err != nil {
		return nil, err
	}
	r.SourceStarted = rec.StartedByFev(s.Socket)
	m.log.Info("migrate: done", "source", s.Socket, "copied", r.Copied, "present", r.Present, "skipped", r.Skipped,
		"failed", r.Failed, "dry_run", p.DryRun, "seconds", time.Since(t0).Seconds())
	return r, nil
}

func (m *Machines) migrateReader(arch string) ([]byte, error) {
	if m.Migrate.Readers == "" {
		return nil, errors.New("this fev has no volume reader (its bundle's Resources/guest/migrate)")
	}
	b, err := os.ReadFile(filepath.Join(m.Migrate.Readers, "fev-migrate-reader-"+arch))
	if err != nil {
		return nil, fmt.Errorf("the volume reader for %s: %w", arch, err)
	}
	return b, nil
}

const portWait = 3 * time.Second

func (m *Machines) portConflict(ctx context.Context, id string) (string, bool) {
	deadline := time.Now().Add(portWait)
	for {
		seen := false
		for _, f := range m.Migrate.Forwards() {
			if f.Owner != id {
				continue
			}
			seen = true
			if f.State == api.ForwardConflict {
				why := f.Error
				if why == "" {
					why = "in use by another program"
				}
				return fmt.Sprintf("its port %s on the Mac: %s", strings.Join(f.Mac, ", "), why), true
			}
		}
		if seen || time.Now().After(deadline) {
			return "", false
		}
		select {
		case <-ctx.Done():
			return "", false
		case <-time.After(200 * time.Millisecond):
		}
	}
}

type migrateSink struct{ m *Machines }

func (s *migrateSink) ImportVolume(ctx context.Context, p agent.VolumeImportParams, r io.Reader) (int64, error) {
	client, err := s.m.engineGuest(ctx)
	if err != nil {
		return 0, err
	}
	s.m.mu.Lock()
	vm := s.m.vm
	s.m.mu.Unlock()
	final := make(chan agent.OperationProgress, 1)
	gop, err := client.VolumeImportWith(ctx, p, func(pr agent.OperationProgress) {
		if pr.State != agent.OperationRunning {
			select {
			case final <- pr:
			default:
			}
		}
	})
	if err != nil {
		return 0, guestError(err)
	}
	cancel := func() {
		cctx, stop := context.WithTimeout(context.Background(), guestCancelBound)
		defer stop()
		client.OperationCancel(cctx, gop.ID)
		select {
		case <-final:
		case <-client.Done():
		case <-cctx.Done():
		}
	}
	if err := sendArchive(ctx, vm, gop, r); err != nil {
		cancel()
		return 0, fmt.Errorf("the volume's stream: %w", err)
	}
	var end agent.OperationProgress
	select {
	case end = <-final:
	case <-client.Done():
		return 0, errors.New("the VM stopped before the guest finished")
	case <-ctx.Done():
		cancel()
		return 0, ctx.Err()
	}
	if end.State != agent.OperationDone {
		if end.Error == "" {
			end.Error = end.State
		}
		return 0, errors.New(end.Error)
	}
	var v agent.VolumeInfo
	if err := json.Unmarshal(end.Result, &v); err != nil || v.Name != p.Name {
		return 0, fmt.Errorf("the guest's import ended with a result that is not this volume's: %s", clip(string(end.Result), 400))
	}
	return v.Files, nil
}

func (s *migrateSink) RemovePaths(ctx context.Context, container string, paths []string) error {
	client, err := s.m.engineGuest(ctx)
	if err != nil {
		return err
	}
	if _, err := client.ContainerRemove(ctx, agent.ContainerRemoveParams{Container: container, Paths: paths}); err != nil {
		return guestError(err)
	}
	return nil
}
