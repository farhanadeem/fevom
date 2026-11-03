package cli

import (
	"encoding/json"
	"strings"
	"testing"

	api "fev/proto/daemon"
	"fev/proto/jsonrpc"
)

var testSources = []api.MigrateSource{
	{ID: "DD-1", Socket: "unix:///Users/ada/.docker/run/docker.sock", Found: []string{"context desktop-linux"}, State: api.SourceRunning,
		Kind: api.SourceDockerDesktop, OperatingSystem: "Docker Desktop", Containers: 3, Images: 4, Volumes: 2},
	{Socket: "unix:///Users/ada/.colima/default/docker.sock", Found: []string{"default socket"}, State: api.SourceStopped,
		Kind: api.SourceColima, CanStart: true},
	{ID: "EMPTY", Socket: "unix:///Users/ada/.other/run/docker.sock", Found: []string{"default socket"}, State: api.SourceRunning, Kind: api.SourceOther, OperatingSystem: "Other"},
}

func migrating(f *fake, res api.MigrateResult) {
	f.on(api.MethodDockerMigrate, func(c *jsonrpc.Conn, params json.RawMessage) (any, error) {
		op := api.Operation{ID: "op-1", Method: api.MethodDockerMigrate, Target: "unix:///Users/ada/.docker/run/docker.sock", State: api.OperationRunning, Phase: "source", Started: "2026-10-30T20:00:00Z"}
		go func() {
			for _, it := range res.Items {
				moving := op
				moving.Phase = it.Kind + "s"
				moving.Item, _ = json.Marshal(it)
				c.Notify(api.NotifyOperationProgress, api.OperationProgress{Subscription: 2, Operation: moving})
			}
			end := op
			end.State, end.Ended = api.OperationDone, "2026-10-30T20:00:09Z"
			end.Result, _ = json.Marshal(res)
			c.Notify(api.NotifyOperationProgress, api.OperationProgress{Subscription: 2, Operation: end})
		}()
		return op, nil
	})
}

func TestDockerMigrateTakesTheOneSourceAndPrintsEachObject(t *testing.T) {
	f := newFake(t)
	f.on(api.MethodMigrateSources, func(*jsonrpc.Conn, json.RawMessage) (any, error) {
		return api.MigrateSources{Sources: testSources[:1]}, nil
	})
	res := api.MigrateResult{Source: testSources[0], Copied: 2, Present: 1, Skipped: 1,
		Items: []api.MigrateItem{
			{Kind: "image", Name: "nginx:alpine", Action: api.MigrateCopy, Bytes: 25 << 20, MS: 1400},
			{Kind: "image", Name: "postgres:17", Action: api.MigratePresent, Reason: "fev has this image"},
			{Kind: "volume", Name: "pgdata", Action: api.MigrateCopy, Bytes: 50 << 20, MS: 260, Reason: "db paused while it was read"},
			{Kind: "container", Name: "web", Action: api.MigrateSkipped, Reason: "fev has a container of this name that no migration made"},
		},
		Running: []string{"db"}}
	migrating(f, res)
	r := f.run("docker", "migrate", "-i=false").want(t, 0)
	if got := f.params(api.MethodDockerMigrate); got != `{"source":"unix:///Users/ada/.docker/run/docker.sock","kinds":["containers","networks","volumes"]}` {
		t.Errorf("the call: %s", got)
	}
	want := `image      copied   nginx:alpine  (25.0 MiB, 1.4 s)
image      present  postgres:17  (fev has this image)
volume     copied   pgdata  (50.0 MiB, 0.3 s, db paused while it was read)
container  skipped  web  (fev has a container of this name that no migration made)
copied 2, present 1, skipped 1, failed 0
ran on the source, made stopped: db (--start starts them)
`
	if r.out != want {
		t.Errorf("out:\n%s\nwant:\n%s", r.out, want)
	}
	failed := res
	failed.Failed, failed.Items = 1, append(res.Items, api.MigrateItem{Kind: "container", Name: "db", Action: api.MigrateFailed, Reason: "its image is not in fev"})
	f = newFake(t)
	f.on(api.MethodMigrateSources, func(*jsonrpc.Conn, json.RawMessage) (any, error) {
		return api.MigrateSources{Sources: testSources}, nil
	})
	migrating(f, failed)
	if r := f.run("docker", "migrate", "--from", "desktop-linux", "--start", "--no-pause", "-a", "-f"); r.code != ExitFailed || !strings.Contains(r.out, "container  failed   db  (its image is not in fev)") {
		t.Errorf("a failed object: %+v", r)
	}
	if got := f.params(api.MethodDockerMigrate); got != `{"source":"unix:///Users/ada/.docker/run/docker.sock","all":true,"force":true,"start":true,"no_pause":true}` {
		t.Errorf("the flags: %s", got)
	}
	if r := f.run("docker", "migrate"); r.code != ExitUsage || !strings.Contains(r.err, "name one with --from") {
		t.Errorf("two sources: %+v", r)
	}
	if r := f.run("docker", "migrate", "--from", "colima"); r.code != ExitUsage || !strings.Contains(r.err, "-y does it without asking") {
		t.Errorf("a stopped source unasked: %+v", r)
	}
	two := append(append([]api.MigrateSource(nil), testSources...), api.MigrateSource{ID: "COLIMA-2", Socket: "unix:///Users/ada/.colima/work/docker.sock",
		Found: []string{"default socket"}, State: api.SourceRunning, Kind: api.SourceColima, Containers: 1})
	f2 := newFake(t)
	f2.on(api.MethodMigrateSources, func(*jsonrpc.Conn, json.RawMessage) (any, error) { return api.MigrateSources{Sources: two}, nil })
	migrating(f2, api.MigrateResult{Source: two[3]})
	f2.run("docker", "migrate", "--from", "colima").want(t, 0)
	if got := f2.params(api.MethodDockerMigrate); !strings.Contains(got, `"source":"unix:///Users/ada/.colima/work/docker.sock"`) {
		t.Errorf("--from a kind of one running: %s", got)
	}
	two[1].State = api.SourceRunning
	f3 := newFake(t)
	f3.on(api.MethodMigrateSources, func(*jsonrpc.Conn, json.RawMessage) (any, error) { return api.MigrateSources{Sources: two}, nil })
	if r := f3.run("docker", "migrate", "--from", "colima"); r.code != ExitUsage || !strings.Contains(r.err, "names more than one source") || f3.called(api.MethodDockerMigrate) {
		t.Errorf("--from a kind of two running: %+v", r)
	}
	r = f.run("docker", "migrate", "--list").want(t, 0)
	if !strings.HasPrefix(r.out, "SOURCE          STATE                       CONTAINERS  IMAGES  VOLUMES  SOCKET\nDocker Desktop  running                     3           4       2        /Users/ada/.docker/run/docker.sock\ncolima          stopped (fev can start it)  -           -       -        /Users/ada/.colima/default/docker.sock\n") {
		t.Errorf("--list:\n%s", r.out)
	}
	if r := f.run("docker", "migrate", "-c=false", "-i=false", "-v=false"); r.code != ExitUsage {
		t.Errorf("nothing to copy: %+v", r)
	}
	f = newFake(t)
	f.on(api.MethodMigrateSources, func(*jsonrpc.Conn, json.RawMessage) (any, error) {
		return api.MigrateSources{Sources: testSources}, nil
	})
	operation(f, api.MethodMigrateStopSource, api.Operation{State: api.OperationDone, Result: json.RawMessage(`{"socket":"unix:///Users/ada/.docker/run/docker.sock","found":["x"],"state":"stopped","kind":"docker-desktop","containers":0,"images":0,"volumes":0,"networks":0}`)})
	f.run("docker", "migrate", "--from", "desktop-linux", "--stop-source").want(t, 0)
	if got := f.params(api.MethodMigrateStopSource); got != `{"source":"unix:///Users/ada/.docker/run/docker.sock"}` {
		t.Errorf("--stop-source: %s", got)
	}
	if f.called(api.MethodDockerMigrate) {
		t.Error("--stop-source copied")
	}
	f = newFake(t)
	f.on(api.MethodMigrateSources, func(*jsonrpc.Conn, json.RawMessage) (any, error) { return api.MigrateSources{}, nil })
	if r := f.run("docker", "migrate"); r.code != ExitFailed || !strings.Contains(r.err, "no other Docker engine found") {
		t.Errorf("no source: %+v", r)
	}
}
