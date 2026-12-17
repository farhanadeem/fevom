package daemon

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"sync"
	"time"

	"fev/proto/agent"
	api "fev/proto/daemon"
)

var ReclaimDelay = 2 * time.Second

var SettleDelay = 5 * time.Minute

var (
	SweepEvery    = 30 * time.Second
	SweepMaxEvery = 5 * time.Minute
)

var ReclaimBound = time.Minute

var errNoAgent = errors.New("the guest's agent is not connected")

type Memory struct {
	After func()

	host Host
	log  *slog.Logger
	call func(ctx context.Context, vm VM, p agent.ReclaimParams) (*agent.Reclaimed, error)

	mu     sync.Mutex
	vm     VM
	timer  *time.Timer
	arming uint64
	paused bool
	owed   bool

	settle       *time.Timer
	settleArming uint64
	settleOwed   bool

	sweep       *time.Timer
	sweepArming uint64
	sweepEvery  time.Duration
	sweeping    bool
}

func (q *Memory) Name() string    { return "memory" }
func (q *Memory) Marks() []string { return nil }

func (q *Memory) Start(h Host) error {
	q.host, q.log = h, h.Log()
	if q.call == nil {
		q.call = func(ctx context.Context, vm VM, p agent.ReclaimParams) (*agent.Reclaimed, error) {
			a := vm.Agent()
			if a == nil {
				return nil, errNoAgent
			}
			return a.MemoryReclaim(ctx, p)
		}
	}
	return nil
}

func (q *Memory) StateChanged(st api.Status) {
	vm, haveVM := q.host.VM()
	switch {
	case st.State == api.StatePaused:
		q.pause(true)
	case haveVM && (st.State == api.StateRunning || (st.State == api.StateStarting && st.Phase == api.PhaseEngine)):
		q.up(vm)
	default:
		q.down()
	}
}

func (q *Memory) ConfigChanged(api.ConfigChange) {}
func (q *Memory) Close()                         { q.down() }

func (q *Memory) WorkEnded() { q.ended() }

func (q *Memory) RunStarted() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.vm == nil {
		return
	}
	q.armSweep(SweepEvery)
}

func (q *Memory) up(vm VM) {
	q.mu.Lock()
	same := q.vm != nil && q.vm.BootID() == vm.BootID()
	q.mu.Unlock()
	if same {
		q.pause(false)
		return
	}
	q.down()
	q.mu.Lock()
	q.vm = vm
	q.mu.Unlock()
}

func (q *Memory) down() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.timer != nil {
		q.timer.Stop()
		q.timer = nil
	}
	q.stopSweep()
	q.stopSettle()
	q.vm, q.owed, q.paused = nil, false, false
}

func (q *Memory) armSettle() {
	q.stopSettle()
	if q.paused {
		q.settleOwed = true
		return
	}
	vm := q.vm
	q.settleArming++
	arming := q.settleArming
	q.settle = time.AfterFunc(SettleDelay, func() { q.settleNow(vm, arming) })
}

func (q *Memory) stopSettle() {
	if q.settle != nil {
		q.settle.Stop()
		q.settle = nil
	}
	q.settleOwed = false
}

func (q *Memory) settleNow(vm VM, arming uint64) {
	q.mu.Lock()
	if q.settleArming != arming || q.vm != vm || q.paused {
		q.mu.Unlock()
		return
	}
	q.settle = nil
	q.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), ReclaimBound)
	defer cancel()
	r, err := q.call(ctx, vm, agent.ReclaimParams{})
	switch {
	case err != nil:
		if !agent.IsNotImplemented(err) && err != errNoAgent {
			q.log.Debug("memory: the second reclaim after work ended failed", "err", err)
		}
	case r.Compacted || r.ReclaimedBytes > 0:
		q.log.Info("memory: the guest gave back what the engine freed after work ended", "ms", math.Round(r.DurationMS),
			"compacted", r.Compacted, "reclaimed_bytes", r.ReclaimedBytes, "left_bytes", r.FileAfterBytes)
	}
}

func (q *Memory) armSweep(wait time.Duration) {
	if q.sweep != nil {
		q.sweep.Stop()
		q.sweep = nil
	}
	q.sweeping, q.sweepEvery = true, wait
	if q.paused {
		return
	}
	vm := q.vm
	q.sweepArming++
	arming := q.sweepArming
	q.sweep = time.AfterFunc(wait, func() { q.sweepNow(vm, arming) })
}

func (q *Memory) stopSweep() {
	if q.sweep != nil {
		q.sweep.Stop()
		q.sweep = nil
	}
	q.sweeping = false
}

func (q *Memory) sweepNow(vm VM, arming uint64) {
	q.mu.Lock()
	if q.sweepArming != arming || q.vm != vm || q.paused {
		q.mu.Unlock()
		return
	}
	q.sweep = nil
	every := q.sweepEvery
	q.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), ReclaimBound)
	defer cancel()
	r, err := q.call(ctx, vm, agent.ReclaimParams{Running: true})
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.vm != vm || q.sweepArming != arming {
		return
	}
	switch {
	case err != nil && (agent.IsNotImplemented(err) || err == errNoAgent):
		q.stopSweep()
		return
	case err != nil:
		q.log.Warn("memory: the sweep of idle containers and machines failed; it is asked again later", "err", err)
		q.armSweep(min(2*every, SweepMaxEvery))
		return
	case r.Running == 0:
		q.stopSweep()
		return
	}
	if r.TrimmedBytes > 0 || r.ReclaimedBytes > 0 {
		q.log.Info("memory: the guest gave back cache of idle running containers and machines", "trimmed_bytes", r.TrimmedBytes,
			"reclaimed_bytes", r.ReclaimedBytes, "running", r.Running, "cold_bytes", r.ColdBytes)
	}
	if r.TrimmedBytes > 0 || r.ColdBytes > agent.ReclaimSlackMiB<<20 {
		q.armSweep(SweepEvery)
	} else {
		q.armSweep(min(2*every, SweepMaxEvery))
	}
}

func (q *Memory) ended() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.vm == nil {
		return
	}
	if q.timer != nil {
		q.timer.Stop()
		q.timer = nil
	}
	q.stopSettle()
	if q.paused {
		q.owed = true
		return
	}
	q.arm()
	if q.sweeping {
		q.armSweep(SweepEvery)
	}
}

func (q *Memory) arm() {
	vm := q.vm
	q.arming++
	arming := q.arming
	q.timer = time.AfterFunc(ReclaimDelay, func() { q.now(vm, arming) })
}

func (q *Memory) pause(paused bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.vm == nil {
		return
	}
	q.paused = paused
	switch {
	case paused && q.timer != nil:
		q.timer.Stop()
		q.timer, q.owed = nil, true
	case !paused && q.owed:
		q.owed = false
		q.arm()
	}
	switch {
	case paused && q.settle != nil:
		q.settle.Stop()
		q.settle, q.settleOwed = nil, true
	case !paused && q.settleOwed:
		q.armSettle()
	}
	switch {
	case paused && q.sweep != nil:
		q.sweep.Stop()
		q.sweep = nil
	case !paused && q.sweeping:
		q.armSweep(q.sweepEvery)
	}
}

func (q *Memory) now(vm VM, arming uint64) {
	q.mu.Lock()
	current := q.vm == vm
	if q.arming == arming {
		q.timer = nil
	}
	q.mu.Unlock()
	if !current {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ReclaimBound)
	defer cancel()
	r, err := q.call(ctx, vm, agent.ReclaimParams{})
	if q.After != nil {
		q.After()
	}
	if err == nil {
		q.mu.Lock()
		if q.vm == vm && q.timer == nil && !q.owed {
			q.armSettle()
		}
		q.mu.Unlock()
	}
	switch {
	case err != nil:
		q.mu.Lock()
		owed := q.paused && q.vm == vm
		if owed {
			q.owed = true
		}
		q.mu.Unlock()
		if owed {
			q.log.Info("memory: the memory reclaim did not finish before the VM was paused; it is made again at the wake", "err", err)
		} else if !agent.IsNotImplemented(err) && err != errNoAgent {
			q.log.Warn("memory: the memory reclaim after work ended failed; the cache stays until the next one", "err", err)
		}
	case r.Skipped != "":
		q.log.Debug("memory: nothing to reclaim after work ended", "why", r.Skipped, "file_bytes", r.FileBeforeBytes)
		q.sweepIfRunning(vm)
	default:
		q.log.Info("memory: the guest gave back file cache after work ended", "ms", math.Round(r.DurationMS),
			"reclaimed_bytes", r.ReclaimedBytes, "left_bytes", r.FileAfterBytes)
		q.sweepIfRunning(vm)
	}
}

func (q *Memory) sweepIfRunning(vm VM) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.vm == vm && !q.sweeping {
		q.armSweep(SweepEvery)
	}
}
