package privhelper

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"fev/proto/usbip"
)

type usbHost interface {
	control(s usbip.Setup, data []byte) (int, uint32, string)
	abortControl()
	pipe(address uint8) (usbPipe, int, error)
	release()
}

type usbPipe interface {
	enqueue(r *usbReq) error
	abort()
	clearStall() uint32
	release()
}

type usbReq struct {
	q       *usbQueue
	ctx     context.Context
	in      bool
	out     []byte
	length  int
	packets []usbip.IsoPacket
	done    func([]byte, []usbip.IsoPacket, error)
	stop    func() bool
	aborted bool
}

type usbResult struct {
	status  uint32
	n       int
	data    []byte
	packets []usbip.IsoPacket
}

const (
	ioReturnAborted       = 0xe00002eb
	ioReturnNoDevice      = 0xe00002c0
	ioReturnNotResponding = 0xe00002ed
	ioReturnOffline       = 0xe00002db
	ioUSBPipeStalled      = 0xe000404f
	ioUSBHostPipeStalled  = 0xe0005000
	ioReturnUnderrun      = 0xe00002e7
)

func ioErr(ctx context.Context, r uint32) error {
	switch {
	case r == 0, r == ioReturnUnderrun:
		return nil
	case r == ioReturnAborted && ctx.Err() != nil:
		return ctx.Err()
	case r == ioUSBHostPipeStalled, r == ioUSBPipeStalled:
		return usbip.ErrStall
	case r == ioReturnNoDevice || r == ioReturnNotResponding || r == ioReturnOffline:
		return usbip.ErrGone
	}
	return fmt.Errorf("IOReturn %#x", r)
}

var errEndpointGone = errors.New("the endpoint left the configuration")

const usbDrainBound = 5 * time.Second

type usbQueue struct {
	pipe  usbPipe
	iface int

	mu                   sync.Mutex
	inflight, redo, held []*usbReq
	aborting             int
	closed               bool
	empty                chan struct{}
}

func newUSBQueue(p usbPipe, iface int) *usbQueue {
	return &usbQueue{pipe: p, iface: iface, empty: make(chan struct{})}
}

func (q *usbQueue) start(r *usbReq) {
	r.q = q
	q.mu.Lock()
	switch {
	case q.closed:
		q.mu.Unlock()
		r.done(nil, nil, errEndpointGone)
		return
	case q.aborting > 0:
		q.held = append(q.held, r)
		q.mu.Unlock()
		return
	}
	err := q.enqueueLocked(r)
	q.mu.Unlock()
	if err != nil {
		r.done(nil, nil, err)
	}
}

func (q *usbQueue) enqueueLocked(r *usbReq) error {
	r.aborted = false
	q.inflight = append(q.inflight, r)
	if err := q.pipe.enqueue(r); err != nil {
		q.inflight = q.inflight[:len(q.inflight)-1]
		return err
	}
	r.stop = context.AfterFunc(r.ctx, func() { q.cancel(r) })
	return nil
}

func (q *usbQueue) cancel(r *usbReq) {
	q.mu.Lock()
	for _, list := range []*[]*usbReq{&q.held, &q.redo} {
		if i := slices.Index(*list, r); i >= 0 {
			*list = slices.Delete(*list, i, i+1)
			q.mu.Unlock()
			r.done(nil, nil, r.ctx.Err())
			return
		}
	}
	if slices.Contains(q.inflight, r) && q.aborting == 0 {
		q.abortLocked()
	}
	q.mu.Unlock()
}

func (q *usbQueue) abortLocked() {
	for _, x := range q.inflight {
		x.aborted = true
	}
	q.aborting = len(q.inflight)
	q.pipe.abort()
}

func (q *usbQueue) completed(r *usbReq, res usbResult) {
	q.mu.Lock()
	i := slices.Index(q.inflight, r)
	if i < 0 {
		q.mu.Unlock()
		return
	}
	q.inflight = slices.Delete(q.inflight, i, i+1)
	r.stop()
	var dones []func()
	again := false
	if r.aborted {
		q.aborting--
		again = res.status == ioReturnAborted && res.n == 0 && r.ctx.Err() == nil && !q.closed
		if again {
			q.redo = append(q.redo, r)
		}
	}
	if !again {
		dones = append(dones, func() { r.done(result(r, res)) })
	}
	if q.aborting == 0 && !q.closed {
		waiting := append(q.redo, q.held...)
		q.redo, q.held = nil, nil
		for _, x := range waiting {
			if x.ctx.Err() != nil {
				dones = append(dones, func() { x.done(nil, nil, x.ctx.Err()) })
			} else if err := q.enqueueLocked(x); err != nil {
				dones = append(dones, func() { x.done(nil, nil, err) })
			}
		}
	}
	if q.closed && len(q.inflight) == 0 {
		close(q.empty)
	}
	q.mu.Unlock()
	for _, d := range dones {
		d()
	}
}

func result(r *usbReq, res usbResult) ([]byte, []usbip.IsoPacket, error) {
	if err := ioErr(r.ctx, res.status); err != nil {
		return nil, nil, err
	}
	if r.packets == nil {
		if r.in {
			return res.data[:min(res.n, len(res.data))], nil, nil
		}
		return nil, nil, nil
	}
	if len(res.packets) != len(r.packets) {
		return nil, nil, fmt.Errorf("%d packets came back of %d", len(res.packets), len(r.packets))
	}
	done := make([]usbip.IsoPacket, len(r.packets))
	for i, p := range r.packets {
		done[i] = usbip.IsoPacket{Offset: p.Offset, Length: p.Length, ActualLength: res.packets[i].ActualLength}
		if s := uint32(res.packets[i].Status); s != 0 && s != ioReturnUnderrun {
			done[i].Status = -usbip.EIO
		}
	}
	if r.in {
		return res.data, done, nil
	}
	return nil, done, nil
}

func (q *usbQueue) close() {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	waiting := append(q.redo, q.held...)
	q.redo, q.held = nil, nil
	if len(q.inflight) > 0 {
		q.abortLocked()
	} else {
		close(q.empty)
	}
	q.mu.Unlock()
	for _, x := range waiting {
		x.done(nil, nil, errEndpointGone)
	}
	select {
	case <-q.empty:
	case <-time.After(usbDrainBound):
		q.mu.Lock()
		stuck := q.inflight
		q.inflight = nil
		q.mu.Unlock()
		for _, x := range stuck {
			x.stop()
			x.done(nil, nil, usbip.ErrGone)
		}
	}
	q.pipe.release()
}

type capturedDevice struct {
	host   usbHost
	gone   <-chan struct{}
	mu     sync.RWMutex
	closed bool
	qmu    sync.Mutex
	queues map[uint8]*usbQueue
	once   sync.Once
	logf   func(format string, args ...any)
	failed map[uint8]bool
}

func newCapturedDevice(h usbHost, gone <-chan struct{}) *capturedDevice {
	return &capturedDevice{host: h, gone: gone, queues: map[uint8]*usbQueue{}}
}

func (c *capturedDevice) Gone() <-chan struct{} { return c.gone }

func (c *capturedDevice) Close() error {
	c.once.Do(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.closed = true
		c.closeQueues(-1)
		c.host.release()
	})
	return nil
}

func (c *capturedDevice) closeQueues(iface int) {
	c.qmu.Lock()
	var closing []*usbQueue
	for addr, q := range c.queues {
		if iface < 0 || q.iface == iface {
			closing = append(closing, q)
			delete(c.queues, addr)
		}
	}
	c.qmu.Unlock()
	var wg sync.WaitGroup
	for _, q := range closing {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q.close()
		}()
	}
	wg.Wait()
}

func (c *capturedDevice) queue(addr uint8) (*usbQueue, error) {
	c.qmu.Lock()
	defer c.qmu.Unlock()
	if q := c.queues[addr]; q != nil {
		return q, nil
	}
	p, iface, err := c.host.pipe(addr)
	if err != nil {
		return nil, err
	}
	q := newUSBQueue(p, iface)
	c.queues[addr] = q
	return q, nil
}

func (c *capturedDevice) Start(ctx context.Context, ep uint8, in bool, out []byte, length int, packets []usbip.IsoPacket, done func([]byte, []usbip.IsoPacket, error)) {
	addr := ep
	if in {
		addr |= 0x80
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		done(nil, nil, usbip.ErrGone)
		return
	}
	q, err := c.queue(addr)
	if err != nil {
		c.failure(addr, err)
		done(nil, nil, err)
		return
	}
	q.start(&usbReq{ctx: ctx, in: in, out: out, length: length, packets: packets, done: func(data []byte, p []usbip.IsoPacket, err error) {
		if err != nil && !errors.Is(err, usbip.ErrStall) && ctx.Err() == nil {
			c.failure(addr, err)
		}
		done(data, p, err)
	}})
}

func (c *capturedDevice) failure(addr uint8, err error) {
	if c.logf == nil {
		return
	}
	c.qmu.Lock()
	first := !c.failed[addr]
	if c.failed == nil {
		c.failed = map[uint8]bool{}
	}
	c.failed[addr] = true
	c.qmu.Unlock()
	if first {
		c.logf("endpoint %#x: %v", addr, err)
	}
}

func (c *capturedDevice) Transfer(ctx context.Context, ep uint8, in bool, out []byte, length int) ([]byte, error) {
	type ended struct {
		data []byte
		err  error
	}
	ch := make(chan ended, 1)
	c.Start(ctx, ep, in, out, length, nil, func(data []byte, _ []usbip.IsoPacket, err error) { ch <- ended{data, err} })
	e := <-ch
	return e.data, e.err
}

func (c *capturedDevice) Control(ctx context.Context, s usbip.Setup, out []byte) ([]byte, error) {
	switch {
	case s.RequestType == 0x00 && s.Request == 0x09:
		return nil, c.reconfigure(ctx, s, -1)
	case s.RequestType == 0x01 && s.Request == 0x0b:
		return nil, c.reconfigure(ctx, s, int(s.Index))
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return nil, usbip.ErrGone
	}
	if s.RequestType == 0x02 && s.Request == 0x01 && s.Value == 0 {
		if q, err := c.queue(uint8(s.Index)); err == nil {
			return nil, ioErr(ctx, q.pipe.clearStall())
		}
	}
	buf := make([]byte, int(s.Length))
	if !s.In() {
		copy(buf, out)
	}
	stop := context.AfterFunc(ctx, c.host.abortControl)
	n, status, msg := c.host.control(s, buf)
	stop()
	if err := ioErr(ctx, status); err != nil {
		if !errors.Is(err, usbip.ErrStall) && ctx.Err() == nil {
			c.failure(0, fmt.Errorf("request %#x %#x value %#x index %#x: %v (%s)", s.RequestType, s.Request, s.Value, s.Index, err, msg))
		}
		return nil, err
	}
	if s.In() {
		return buf[:min(n, len(buf))], nil
	}
	return nil, nil
}

func (c *capturedDevice) reconfigure(ctx context.Context, s usbip.Setup, iface int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return usbip.ErrGone
	}
	t0 := time.Now()
	c.closeQueues(iface)
	_, status, msg := c.host.control(s, nil)
	err := ioErr(ctx, status)
	if c.logf != nil {
		c.logf("request %#x value %d interface %d: %v in %v (%s)", s.Request, s.Value, iface, err, time.Since(t0).Round(time.Millisecond), msg)
	}
	return err
}
