package privhelper

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fev/proto/usbip"
)

type fakeHost struct {
	mu       sync.Mutex
	auto     bool
	pipes    map[uint8][]*fakePipe
	copies   int
	releases int
	controls []usbip.Setup
	released bool
}

func (h *fakeHost) control(s usbip.Setup, data []byte) (int, uint32, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.controls = append(h.controls, s)
	return 0, 0, ""
}

func (h *fakeHost) abortControl() {}

func (h *fakeHost) pipe(addr uint8) (usbPipe, int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released {
		return nil, 0, errors.New("released")
	}
	p := &fakePipe{h: h, auto: h.auto, ch: make(chan func(), 4096)}
	go func() {
		for f := range p.ch {
			f()
		}
	}()
	if h.pipes == nil {
		h.pipes = map[uint8][]*fakePipe{}
	}
	h.pipes[addr] = append(h.pipes[addr], p)
	h.copies++
	return p, int(addr&0x0f) % 2, nil
}

func (h *fakeHost) release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.released = true
}

func (h *fakeHost) last(addr uint8) *fakePipe {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.pipes[addr]
	return l[len(l)-1]
}

type fakePipe struct {
	h        *fakeHost
	auto     bool
	mu       sync.Mutex
	held     []*usbReq
	log      []*usbReq
	released bool
	clears   int
	ch       chan func()
}

func (p *fakePipe) enqueue(r *usbReq) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released {
		panic("a request on a released pipe")
	}
	p.log = append(p.log, r)
	if p.auto {
		p.ch <- func() { r.q.completed(r, usbResult{n: r.length, data: make([]byte, r.length)}) }
		return nil
	}
	p.held = append(p.held, r)
	return nil
}

func (p *fakePipe) abort() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range p.held {
		p.ch <- func() { r.q.completed(r, usbResult{status: ioReturnAborted}) }
	}
	p.held = nil
}

func (p *fakePipe) give(data string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.held[0]
	p.held = p.held[1:]
	p.ch <- func() { r.q.completed(r, usbResult{n: len(data), data: []byte(data)}) }
}

func (p *fakePipe) clearStall() uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clears++
	return 0
}

func (p *fakePipe) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.released = true
	p.h.mu.Lock()
	p.h.releases++
	p.h.mu.Unlock()
}

type ended struct {
	data string
	err  error
}

func read(c *capturedDevice, ctx context.Context, ep uint8) chan ended {
	ch := make(chan ended, 1)
	c.Start(ctx, ep, true, nil, 64, nil, func(d []byte, _ []usbip.IsoPacket, err error) { ch <- ended{string(d), err} })
	return ch
}

func wait(t *testing.T, ch chan ended, what string) ended {
	t.Helper()
	select {
	case e := <-ch:
		return e
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not end", what)
	}
	return ended{}
}

func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestAnUnlinkEndsOnlyTheReadItNames(t *testing.T) {
	h := &fakeHost{}
	c := newCapturedDevice(h, nil)
	ctx2, cancel2 := context.WithCancel(context.Background())
	r1 := read(c, context.Background(), 1)
	r2 := read(c, ctx2, 1)
	r3 := read(c, context.Background(), 1)
	p := h.last(0x81)
	cancel2()
	if e := wait(t, r2, "the unlinked read"); !errors.Is(e.err, context.Canceled) {
		t.Errorf("the unlinked read: %+v", e)
	}
	r4 := read(c, context.Background(), 1)
	until(t, "the reads given again", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.held) == 3
	})
	p.mu.Lock()
	var order []*usbReq
	order = append(order, p.log...)
	p.mu.Unlock()
	if len(order) != 6 || order[3] != order[0] || order[4] != order[2] || slices.Contains(order[3:], order[1]) {
		t.Errorf("the pipe was given %d requests in the wrong order", len(order))
	}
	p.give("a")
	p.give("b")
	p.give("c")
	for i, want := range []struct {
		ch   chan ended
		data string
	}{{r1, "a"}, {r3, "b"}, {r4, "c"}} {
		if e := wait(t, want.ch, "a read"); e.err != nil || e.data != want.data {
			t.Errorf("read %d: %+v, want %q", i, e, want.data)
		}
	}
}

func TestSetInterfaceReplacesOnlyItsInterfacesPipes(t *testing.T) {
	h := &fakeHost{}
	c := newCapturedDevice(h, nil)
	r1 := read(c, context.Background(), 1)
	r2 := read(c, context.Background(), 2)
	if _, err := c.Control(context.Background(), usbip.Setup{RequestType: 0x01, Request: 0x0b, Value: 1, Index: 0}, nil); err != nil {
		t.Fatal(err)
	}
	if e := wait(t, r2, "the read of interface 0"); e.err == nil {
		t.Errorf("a read of the replaced interface: %+v", e)
	}
	h.mu.Lock()
	if h.releases != 1 || len(h.controls) != 1 {
		t.Errorf("%d pipes released, %d requests sent", h.releases, len(h.controls))
	}
	h.mu.Unlock()
	select {
	case e := <-r1:
		t.Fatalf("interface 1's read ended: %+v", e)
	default:
	}
	read(c, context.Background(), 2)
	h.mu.Lock()
	n := len(h.pipes[0x82])
	h.mu.Unlock()
	if n != 2 {
		t.Errorf("endpoint 0x82 has %d pipes, want a new one", n)
	}
	h.last(0x81).give("x")
	if e := wait(t, r1, "interface 1's read"); e.data != "x" {
		t.Errorf("interface 1's read: %+v", e)
	}
	c.Close()
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.released || h.releases != h.copies {
		t.Errorf("closed: released %v, %d of %d pipes", h.released, h.releases, h.copies)
	}
}

func TestConcurrentTransfersAndConfigurationsAreSerialized(t *testing.T) {
	h := &fakeHost{auto: true}
	c := newCapturedDevice(h, nil)
	var wg sync.WaitGroup
	var started, ended atomic.Int64
	stop := make(chan struct{})
	for ep := uint8(1); ep <= 4; ep++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				started.Add(1)
				c.Start(context.Background(), ep, ep%2 == 1, make([]byte, 8), 8, nil, func([]byte, []usbip.IsoPacket, error) { ended.Add(1) })
			}
		}()
	}
	until(t, "transfers under way", func() bool { return started.Load() > 200 })
	for i := 0; i < 50; i++ {
		if i%10 == 0 {
			time.Sleep(time.Millisecond)
		}
		if _, err := c.Control(context.Background(), usbip.Setup{RequestType: 0, Request: 9, Value: 1}, nil); err != nil {
			t.Fatal(err)
		}
	}
	c.Close()
	close(stop)
	wg.Wait()
	until(t, "every transfer ended", func() bool { return ended.Load() == started.Load() })
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.releases != h.copies || h.copies < 2 {
		t.Errorf("%d pipes copied, %d released", h.copies, h.releases)
	}
}

func TestBothStallCodesAreStalls(t *testing.T) {
	for _, r := range []uint32{0xe0005000, 0xe000404f} {
		if err := ioErr(context.Background(), r); !errors.Is(err, usbip.ErrStall) {
			t.Errorf("IOReturn %#x: %v, not a stall", r, err)
		}
	}
}

func TestClearHaltIsThePipesClear(t *testing.T) {
	h := &fakeHost{}
	c := newCapturedDevice(h, nil)
	read(c, context.Background(), 2)
	if _, err := c.Control(context.Background(), usbip.Setup{RequestType: 0x02, Request: 0x01, Value: 0, Index: 0x82}, nil); err != nil {
		t.Fatal(err)
	}
	p := h.last(0x82)
	p.mu.Lock()
	clears := p.clears
	p.mu.Unlock()
	h.mu.Lock()
	sent := len(h.controls)
	h.mu.Unlock()
	if clears != 1 || sent != 0 {
		t.Errorf("the pipe cleared %d times, %d requests sent to the device; want 1 and 0", clears, sent)
	}
}
