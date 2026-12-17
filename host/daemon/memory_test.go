package daemon

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fev/proto/agent"
	api "fev/proto/daemon"
	"fev/proto/vmmctl"
)

type memVM struct{ boot string }

func (v memVM) VsockPath(uint32) string { return "" }
func (v memVM) Agent() *agent.Client    { return nil }
func (v memVM) BootID() string          { return v.boot }
func (v memVM) Control() *vmmctl.Client { return nil }

type memHost struct {
	Host
	mu sync.Mutex
	vm VM
}

func (h *memHost) Log() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
func (h *memHost) VM() (VM, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.vm, h.vm != nil
}

type memWorld struct {
	t           *testing.T
	h           *memHost
	q           *Memory
	reclaims    chan time.Time
	sweeps      chan time.Time
	sweepAnswer chan *agent.Reclaimed
	boots       int
}

func newMemWorld(t *testing.T) *memWorld {
	t.Helper()
	old := ReclaimDelay
	ReclaimDelay = 150 * time.Millisecond
	t.Cleanup(func() { ReclaimDelay = old })
	w := &memWorld{t: t, h: &memHost{}, reclaims: make(chan time.Time, 16), sweeps: make(chan time.Time, 64), sweepAnswer: make(chan *agent.Reclaimed, 64)}
	w.q = &Memory{call: func(_ context.Context, _ VM, p agent.ReclaimParams) (*agent.Reclaimed, error) {
		if p.Running {
			w.sweeps <- time.Now()
			select {
			case r := <-w.sweepAnswer:
				return r, nil
			default:
				return &agent.Reclaimed{}, nil
			}
		}
		w.reclaims <- time.Now()
		return &agent.Reclaimed{ReclaimedBytes: 1 << 30, FloorMiB: agent.DefaultReclaimFloorMiB}, nil
	}}
	if err := w.q.Start(w.h); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.q.Close)
	return w
}

func (w *memWorld) to(state, phase, engine string) {
	w.h.mu.Lock()
	switch {
	case state == api.StateStopped:
		w.h.vm = nil
	case w.h.vm == nil:
		w.boots++
		w.h.vm = memVM{boot: "boot" + string(rune('0'+w.boots))}
	}
	w.h.mu.Unlock()
	w.q.StateChanged(api.Status{State: state, Phase: phase, Engine: engine})
}

func (w *memWorld) boot() { w.to(api.StateRunning, "", api.EngineReady) }

func (w *memWorld) none(why string) {
	w.t.Helper()
	select {
	case <-w.reclaims:
		w.t.Fatalf("a reclaim %s", why)
	case <-time.After(3 * ReclaimDelay):
	}
}

func (w *memWorld) one(since time.Time, why string) {
	w.t.Helper()
	select {
	case at := <-w.reclaims:
		if at.Sub(since) < ReclaimDelay*3/5 {
			w.t.Errorf("the reclaim %s came %v after it, before the delay of %v", why, at.Sub(since), ReclaimDelay)
		}
	case <-time.After(5 * time.Second):
		w.t.Fatalf("no reclaim %s", why)
	}
}

func TestWorkEndingIsFollowedByOneReclaim(t *testing.T) {
	w := newMemWorld(t)
	w.boot()
	w.q.RunStarted()
	w.none("with no work ended")
	var last time.Time
	for range 5 {
		w.q.WorkEnded()
		last = time.Now()
		time.Sleep(ReclaimDelay / 5)
	}
	w.one(last, "after the burst")
	w.none("a second time for one burst")
	w.q.WorkEnded()
	w.to(api.StateStopping, "", api.EngineStopping)
	w.none("after the VM began to stop")
	w.to(api.StateStopped, "", api.EngineStopped)
	w.q.WorkEnded()
	w.to(api.StateStarting, api.PhaseInit, api.EngineStopped)
	w.q.WorkEnded()
	w.none("with no guest to ask")
}

func TestTheReclaimIsMadeWithTheEngineOffFailedOrStarting(t *testing.T) {
	for _, c := range []struct{ name, state, phase, engine string }{
		{"off", api.StateRunning, "", api.EngineOff},
		{"failed", api.StateStarting, api.PhaseEngine, api.EngineFailed},
		{"starting", api.StateStarting, api.PhaseEngine, api.EngineStarting},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newMemWorld(t)
			w.to(c.state, c.phase, c.engine)
			w.q.WorkEnded()
			w.one(time.Now(), "after a machine's stop")
			w.none("a second time")
		})
	}
}

func TestAReclaimOwedWhenTheVMIsPausedWaitsForTheWake(t *testing.T) {
	w := newMemWorld(t)
	w.boot()
	w.q.WorkEnded()
	w.to(api.StatePaused, "", api.EngineReady)
	w.none("while paused")
	woke := time.Now()
	w.boot()
	w.one(woke, "after the wake")
	w.none("a second time after the wake")
	w.to(api.StatePaused, "", api.EngineReady)
	w.boot()
	w.none("at a wake that owed none")
	w.to(api.StatePaused, "", api.EngineReady)
	w.q.WorkEnded()
	w.none("while paused")
	woke = time.Now()
	w.boot()
	w.one(woke, "after a wake owed one")
}

func TestASecondReclaimFollowsOnceTheEnginesHeapsHaveComeBack(t *testing.T) {
	old := SettleDelay
	SettleDelay = 400 * time.Millisecond
	t.Cleanup(func() { SettleDelay = old })
	w := newMemWorld(t)
	settled := func(since time.Time, why string) {
		t.Helper()
		select {
		case at := <-w.reclaims:
			if d := at.Sub(since); d < SettleDelay*3/5 {
				t.Errorf("the second reclaim %s came %v after the first, before the delay of %v", why, d, SettleDelay)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no second reclaim %s", why)
		}
	}
	none := func(why string) {
		t.Helper()
		select {
		case <-w.reclaims:
			t.Fatalf("a reclaim %s", why)
		case <-time.After(3 * SettleDelay):
		}
	}
	w.boot()
	w.q.WorkEnded()
	w.one(time.Now(), "after work ended")
	settled(time.Now(), "after the first")
	none("a third time")
	w.q.WorkEnded()
	w.one(time.Now(), "after work ended")
	time.Sleep(SettleDelay / 2)
	w.q.WorkEnded()
	w.one(time.Now(), "after more work ended")
	settled(time.Now(), "after the last first")
	none("a third time after more work")
	w.q.WorkEnded()
	w.one(time.Now(), "before the pause")
	w.to(api.StatePaused, "", api.EngineReady)
	none("while paused")
	woke := time.Now()
	w.boot()
	settled(woke, "after the wake")
	w.q.WorkEnded()
	w.one(time.Now(), "before the stop")
	w.to(api.StateStopping, "", api.EngineStopping)
	none("after the VM began to stop")
}

func TestTheSweepRunsWhileContainersOrMachinesRun(t *testing.T) {
	oldEvery, oldMax := SweepEvery, SweepMaxEvery
	SweepEvery, SweepMaxEvery = 100*time.Millisecond, 400*time.Millisecond
	t.Cleanup(func() { SweepEvery, SweepMaxEvery = oldEvery, oldMax })
	w := newMemWorld(t)
	w.to(api.StateRunning, "", api.EngineOff)
	gap := func(why string, want time.Duration, since time.Time) time.Time {
		t.Helper()
		select {
		case at := <-w.sweeps:
			if d := at.Sub(since); d < want*3/5 || d > want*3 {
				t.Errorf("the sweep %s came after %v; want about %v", why, d, want)
			}
			return at
		case <-time.After(5 * time.Second):
			t.Fatalf("no sweep %s", why)
		}
		return time.Time{}
	}
	none := func(why string, wait time.Duration) {
		t.Helper()
		select {
		case <-w.sweeps:
			t.Fatalf("a sweep %s", why)
		case <-time.After(wait):
		}
	}
	none("before anything started", 3*SweepEvery)
	w.q.RunStarted()
	start := time.Now()
	w.sweepAnswer <- &agent.Reclaimed{Running: 1, TrimmedBytes: 300 << 20}
	at := gap("after the start", SweepEvery, start)
	for _, want := range []time.Duration{SweepEvery, 2 * SweepEvery, 4 * SweepEvery, 4 * SweepEvery} {
		w.sweepAnswer <- &agent.Reclaimed{Running: 1}
		at = gap("while one runs", want, at)
	}
	w.to(api.StatePaused, "", api.EngineOff)
	none("while paused", 3*SweepMaxEvery)
	woke := time.Now()
	w.sweepAnswer <- &agent.Reclaimed{Running: 0}
	w.to(api.StateRunning, "", api.EngineOff)
	gap("after the wake", SweepMaxEvery, woke)
	none("once none ran", 3*SweepMaxEvery)
}

func TestAMachinesStopIsFollowedByAReclaimWithDockerOff(t *testing.T) {
	old := ReclaimDelay
	ReclaimDelay = 100 * time.Millisecond
	t.Cleanup(func() { ReclaimDelay = old })
	var calls atomic.Int32
	q := &Memory{}
	q.call = func(ctx context.Context, vm VM, p agent.ReclaimParams) (*agent.Reclaimed, error) {
		if !p.Running {
			calls.Add(1)
		}
		return vm.Agent().MemoryReclaim(ctx, p)
	}
	f := machinesDaemon(t, []string{"cache-mib=600"}, func(f *fixture) { f.opts.Modules = append(f.opts.Modules, q) })
	if _, err := f.c.ConfigSet(bg, map[string]any{api.KeyDockerEnabled: false}); err != nil {
		t.Fatal(err)
	}
	f.create("dev", "ubuntu")
	f.machineIs("dev", api.MachineRunning)
	if st, err := f.c.Status(bg); err != nil || st.Engine != api.EngineOff {
		t.Fatalf("the engine is %q, not off: %v", st.Engine, err)
	}
	n := passes(t, &calls, 0, "no reclaim after the create")
	if _, err := f.c.StopMachine(bg, api.MachinesStopParams{Name: "dev"}); err != nil {
		t.Fatal(err)
	}
	passes(t, &calls, n, "no reclaim after the stop")
}
