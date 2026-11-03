package daemon

import (
	"sync/atomic"
	"testing"
	"time"

	"fev/proto/agent"
	api "fev/proto/daemon"
)

type workEnds struct{ n, starts atomic.Int32 }

func (w *workEnds) Name() string                   { return "work-ends" }
func (w *workEnds) Marks() []string                { return nil }
func (w *workEnds) Start(Host) error               { return nil }
func (w *workEnds) StateChanged(api.Status)        {}
func (w *workEnds) ConfigChanged(api.ConfigChange) {}
func (w *workEnds) Close()                         {}
func (w *workEnds) WorkEnded()                     { w.n.Add(1) }
func (w *workEnds) RunStarted()                    { w.starts.Add(1) }

func (w *workEnds) past(t *testing.T, n int32, what string) int32 {
	t.Helper()
	return passes(t, &w.n, n, what+": work was not said to have ended")
}

func passes(t *testing.T, c *atomic.Int32, n int32, failure string) int32 {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for c.Load() <= n {
		if time.Now().After(deadline) {
			t.Fatal(failure)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return c.Load()
}

func TestAMachinesCreateStopAndDeleteEndWork(t *testing.T) {
	w := &workEnds{}
	f := machinesDaemon(t, []string{"machine-quiet-stop=1"}, func(f *fixture) { f.opts.Modules = append(f.opts.Modules, w) })
	f.create("dev", "ubuntu")
	n := w.past(t, 0, "the create")
	f.machineIs("dev", api.MachineRunning)
	started := passes(t, &w.starts, 0, "the create's start was not said")
	if _, err := f.c.StopMachine(bg, api.MachinesStopParams{Name: "dev"}); err != nil {
		t.Fatal(err)
	}
	n = w.past(t, n, "the stop")
	if _, err := f.c.StartMachine(bg, "dev"); err != nil {
		t.Fatal(err)
	}
	f.machineIs("dev", api.MachineRunning)
	passes(t, &w.starts, started, "the start was not said")
	time.Sleep(200 * time.Millisecond)
	n = w.n.Load()
	if err := f.c.DeleteMachine(bg, api.MachinesStopParams{Name: "dev"}); err != nil {
		t.Fatal(err)
	}
	w.past(t, n, "the delete")
}

func TestAShutdownInsideAMachineEndsWork(t *testing.T) {
	w := &workEnds{}
	f := machinesDaemon(t, func(f *fixture) { f.opts.Modules = append(f.opts.Modules, w) })
	f.create("dev", "ubuntu")
	f.machineIs("dev", api.MachineRunning)
	time.Sleep(200 * time.Millisecond)
	n := w.n.Load()
	info := agent.MachineInfo{Name: "dev", State: agent.MachineRunning}
	f.m.guestState(agent.MachineState{MachineInfo: info})
	time.Sleep(200 * time.Millisecond)
	if w.n.Load() != n {
		t.Fatal("a running machine's state ended work")
	}
	info.State = agent.MachineStopped
	f.m.guestState(agent.MachineState{MachineInfo: info})
	w.past(t, n, "the shutdown inside")
}
