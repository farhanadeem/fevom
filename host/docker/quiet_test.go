package docker

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"fev/host/daemon"
	"fev/host/docker/engine"
	"fev/proto/agent"
)

type quietWorld struct {
	*world
	seen chan engine.Event
}

func newQuietWorld(t *testing.T) *quietWorld {
	t.Helper()
	old := LongLived
	LongLived = 100 * time.Millisecond
	t.Cleanup(func() { LongLived = old })
	q := &quietWorld{world: newWorld(t, Options{Autostart: true}), seen: make(chan engine.Event, 64)}
	q.m.trimCall = func(context.Context, daemon.VM) (*agent.TrimResult, error) { return &agent.TrimResult{}, nil }
	q.m.Subscribe(func(e engine.Event) { q.seen <- e })
	q.boot()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(strings.Join(q.engine.Stats().Paths, " "), "GET /containers/json") {
		if time.Now().After(deadline) {
			t.Fatal("the feed never listed the containers")
		}
		time.Sleep(time.Millisecond)
	}
	return q
}

func (q *quietWorld) emit(kind, action string) {
	q.t.Helper()
	q.engine.Emit(kind, action, "x", nil)
	select {
	case <-q.seen:
	case <-time.After(5 * time.Second):
		q.t.Fatalf("%s %s never arrived", kind, action)
	}
}

func (q *quietWorld) none(ch chan time.Time, why string) {
	q.t.Helper()
	select {
	case <-ch:
		q.t.Fatalf("told %s", why)
	case <-time.After(3 * LongLived):
	}
}

func (q *quietWorld) one(ch chan time.Time, why string) {
	q.t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		q.t.Fatalf("not told %s", why)
	}
}

func TestTheEnginesEventsTellTheDaemonWhatEndsWorkAndWhatStarts(t *testing.T) {
	q := newQuietWorld(t)
	for _, e := range [][2]string{{"container", "exec_die"}, {"container", "health_status: healthy"}, {"image", "pull"}, {"network", "create"}, {"volume", "create"}} {
		q.emit(e[0], e[1])
	}
	q.none(q.workEnds, "of work ended with none ended")
	q.none(q.runStarts, "of a start with none started")
	q.emit("container", "start")
	q.one(q.runStarts, "of a container's start")
	q.none(q.workEnds, "of work ended at a start")
	for _, e := range [][2]string{{"container", "die"}, {"container", "destroy"}, {"volume", "destroy"}, {"image", "delete"}} {
		q.emit(e[0], e[1])
		q.one(q.workEnds, "of "+e[0]+" "+e[1])
	}
	q.none(q.runStarts, "of a start at an end")
}

func (q *quietWorld) connect() net.Conn {
	q.t.Helper()
	before := q.engine.Stats().Connections
	c, err := net.Dial("unix", q.m.Socket())
	if err != nil {
		q.t.Fatal(err)
	}
	q.t.Cleanup(func() { c.Close() })
	deadline := time.Now().Add(5 * time.Second)
	for q.engine.Stats().Connections == before {
		if time.Now().After(deadline) {
			q.t.Fatal("the connection never reached the engine")
		}
		time.Sleep(time.Millisecond)
	}
	return c
}

func TestALongConnectionOrALoadEndsWorkAndAQuestionDoesNot(t *testing.T) {
	q := newQuietWorld(t)
	q.connect()
	for i := 0; i < 8; i++ {
		for _, path := range []string{"/_ping", "/v1.47/containers/json", "/v1.47/containers/x/json", "/v1.47/images/json"} {
			q.get(path)
		}
		time.Sleep(LongLived / 4)
	}
	q.none(q.workEnds, "of work ended for questions")

	long := q.connect()
	time.Sleep(LongLived + LongLived/2)
	long.Close()
	q.one(q.workEnds, "of a long connection's end")
	q.none(q.workEnds, "twice for one connection")

	q.m.proxy.OnWorkEnded(time.Hour, q.WorkEnded)
	before := len(q.engine.Stats().Paths)
	resp, err := q.client().Post("http://docker/v1.47/images/load?quiet=1", "application/x-tar", strings.NewReader("not a tar"))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if paths := q.engine.Stats().Paths[before:]; !strings.Contains(strings.Join(paths, " "), "/images/load") {
		t.Fatalf("the load did not reach the engine: %v", paths)
	}
	q.one(q.workEnds, "of a short docker load's end")
	q.none(q.workEnds, "twice for one load")
}
