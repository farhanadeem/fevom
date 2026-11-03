package usbip

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"
)

type queueDev struct {
	mu      sync.Mutex
	waiting []*queued
	most    int
	started chan struct{}
}

type queued struct {
	ctx  context.Context
	done func([]byte, []IsoPacket, error)
	once sync.Once
}

func (q *queued) end(data []byte, err error) { q.once.Do(func() { q.done(data, nil, err) }) }

func (*queueDev) Control(context.Context, Setup, []byte) ([]byte, error) { return nil, ErrStall }
func (*queueDev) Transfer(context.Context, uint8, bool, []byte, int) ([]byte, error) {
	panic("Transfer called on a QueueDevice")
}

func (d *queueDev) Start(ctx context.Context, ep uint8, in bool, out []byte, length int, packets []IsoPacket, done func([]byte, []IsoPacket, error)) {
	q := &queued{ctx: ctx, done: done}
	d.mu.Lock()
	d.waiting = append(d.waiting, q)
	d.most = max(d.most, len(d.waiting))
	d.mu.Unlock()
	context.AfterFunc(ctx, func() {
		d.mu.Lock()
		for i, w := range d.waiting {
			if w == q {
				d.waiting = append(d.waiting[:i], d.waiting[i+1:]...)
			}
		}
		d.mu.Unlock()
		q.end(nil, ctx.Err())
	})
	d.started <- struct{}{}
}

func (d *queueDev) next(data []byte) {
	d.mu.Lock()
	q := d.waiting[0]
	d.waiting = d.waiting[1:]
	d.mu.Unlock()
	q.end(data, nil)
}

func replies(host net.Conn) chan *Reply {
	ch := make(chan *Reply, 256)
	go func() {
		defer close(ch)
		for {
			_, r, err := ReadReply(host, func(uint32) (bool, int32) { return true, 0 })
			if err != nil {
				return
			}
			ch <- r
		}
	}()
	return ch
}

func nextReplies(t *testing.T, ch chan *Reply, n int) map[uint32]*Reply {
	t.Helper()
	got := map[uint32]*Reply{}
	for len(got) < n {
		select {
		case r, ok := <-ch:
			if !ok {
				t.Fatalf("the connection ended after %d replies", len(got))
			}
			got[r.Seq] = r
		case <-time.After(5 * time.Second):
			t.Fatalf("%d replies of %d", len(got), n)
		}
	}
	return got
}

func TestAQueueDeviceHoldsAnEndpointsReadsAtOnce(t *testing.T) {
	host, conn := net.Pipe()
	d := &queueDev{started: make(chan struct{}, 2*QueueDepth)}
	served := make(chan error, 1)
	go func() { served <- Serve(conn, d, nil) }()
	ch := replies(host)
	go func() {
		for seq := uint32(1); seq <= QueueDepth+4; seq++ {
			host.Write(AppendSubmit(nil, &Submit{Seq: seq, Dir: DirIn, EP: 1, Length: 64}))
		}
	}()
	for i := 0; i < QueueDepth; i++ {
		<-d.started
	}
	select {
	case <-d.started:
		t.Fatal("more than QueueDepth reads were started at once")
	case <-time.After(100 * time.Millisecond):
	}
	for i := 0; i < 4; i++ {
		d.next([]byte{byte(i + 1)})
		<-d.started
	}
	got := nextReplies(t, ch, 4)
	for seq := uint32(1); seq <= 4; seq++ {
		if r := got[seq]; r == nil || r.Status != 0 || len(r.Data) != 1 || r.Data[0] != byte(seq) {
			t.Errorf("read %d: %+v", seq, r)
		}
	}
	go host.Write(AppendUnlink(nil, &Unlink{Seq: 100, Victim: 10}))
	got = nextReplies(t, ch, 1)
	if r := got[100]; r == nil || r.Status != -ECONNRESET {
		t.Errorf("unlink: %+v", got)
	}
	d.next([]byte{5})
	if r := nextReplies(t, ch, 1)[5]; r == nil || r.Data[0] != 5 {
		t.Errorf("read 5 after the unlink: %+v", r)
	}
	host.Close()
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return at the connection's end")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.waiting) != 0 || d.most != QueueDepth {
		t.Errorf("after the end: %d held, at most %d", len(d.waiting), d.most)
	}
}

type waitDev struct{}

func (waitDev) Control(context.Context, Setup, []byte) ([]byte, error) { return nil, ErrStall }
func (waitDev) Transfer(ctx context.Context, ep uint8, in bool, out []byte, length int) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestTheBytesAConnectionHoldsAreBounded(t *testing.T) {
	host, conn := net.Pipe()
	defer host.Close()
	go Serve(conn, waitDev{}, nil)
	ch := replies(host)
	n := MaxPending / MaxTransfer
	go func() {
		for seq := uint32(1); seq <= uint32(n)+1; seq++ {
			host.Write(AppendSubmit(nil, &Submit{Seq: seq, Dir: DirIn, EP: 2, Length: MaxTransfer}))
		}
	}()
	got := nextReplies(t, ch, 1)
	if r := got[uint32(n)+1]; r == nil || r.Status != -ENOMEM {
		t.Fatalf("the submit past the bound: %+v", got)
	}
	go host.Write(AppendUnlink(nil, &Unlink{Seq: 200, Victim: 1}))
	if r := nextReplies(t, ch, 1)[200]; r == nil || r.Status != -ECONNRESET {
		t.Fatalf("unlink: %+v", r)
	}
	host.Write(AppendSubmit(nil, &Submit{Seq: 300, Dir: DirIn, EP: 2, Length: MaxTransfer}))
	select {
	case r := <-ch:
		t.Fatalf("a submit after the unlink: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
}
