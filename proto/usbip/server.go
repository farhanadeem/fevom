package usbip

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
)

type Setup struct {
	RequestType uint8
	Request     uint8
	Value       uint16
	Index       uint16
	Length      uint16
}

func (s Setup) In() bool { return s.RequestType&0x80 != 0 }

func parseSetup(b [8]byte) Setup {
	return Setup{b[0], b[1], uint16(b[2]) | uint16(b[3])<<8, uint16(b[4]) | uint16(b[5])<<8, uint16(b[6]) | uint16(b[7])<<8}
}

var ErrStall = errors.New("usbip: stall")

var ErrGone = errors.New("usbip: device gone")

type Device interface {
	Control(ctx context.Context, s Setup, out []byte) ([]byte, error)
	Transfer(ctx context.Context, ep uint8, in bool, out []byte, length int) ([]byte, error)
}

type IsoDevice interface {
	Iso(ctx context.Context, ep uint8, in bool, out []byte, packets []IsoPacket) (data []byte, done []IsoPacket, err error)
}

type QueueDevice interface {
	Device
	Start(ctx context.Context, ep uint8, in bool, out []byte, length int, packets []IsoPacket, done func(data []byte, packets []IsoPacket, err error))
}

const QueueDepth = 32

const MaxPending = 64 << 20

type Stats struct {
	Submits, Unlinks  uint64
	BytesIn, BytesOut uint64
}

type urb struct {
	s      *Submit
	ctx    context.Context
	cancel context.CancelFunc
	size   int
}

type pipe struct {
	q     chan *urb
	slots chan struct{}
}

func Serve(conn net.Conn, dev Device, st *Stats) error {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	qdev, queued := dev.(QueueDevice)
	var (
		wmu     sync.Mutex
		mu      sync.Mutex
		pending = map[uint32]*urb{}
		pipes   = map[uint32]*pipe{}
		held    int
		wg      sync.WaitGroup
		started sync.WaitGroup
		failed  error
		statsMu sync.Mutex
	)
	count := func(fn func(*Stats)) {
		if st != nil {
			statsMu.Lock()
			fn(st)
			statsMu.Unlock()
		}
	}
	write := func(b []byte) {
		wmu.Lock()
		defer wmu.Unlock()
		if _, err := conn.Write(b); err != nil && failed == nil {
			failed = err
			stop()
		}
	}
	finish := func(u *urb) {
		mu.Lock()
		held -= u.size
		mu.Unlock()
	}
	taken := func(u *urb) bool {
		mu.Lock()
		defer mu.Unlock()
		_, live := pending[u.s.Seq]
		delete(pending, u.s.Seq)
		return live
	}
	complete := func(u *urb, data []byte, err error) {
		if !taken(u) {
			return
		}
		in := u.s.Dir == DirIn
		r := &Reply{Seq: u.s.Seq, NumPackets: u.s.NumPackets}
		switch {
		case err == nil:
			if in {
				if len(data) > int(u.s.Length) {
					data = data[:u.s.Length]
				}
				r.Data = data
				count(func(st *Stats) { st.BytesIn += uint64(len(data)) })
			} else {
				r.Actual = u.s.Length
				count(func(st *Stats) { st.BytesOut += uint64(u.s.Length) })
			}
		case errors.Is(err, ErrStall):
			r.Status = -EPIPE
		case errors.Is(err, ErrGone):
			r.Status = -ENODEV
			stop()
		default:
			r.Status = -EIO
		}
		write(AppendReply(nil, r, in))
	}
	failIso := func(s *Submit, status int32) {
		r := &Reply{Seq: s.Seq, NumPackets: s.NumPackets, StartFrame: s.StartFrame, Status: status}
		r.Iso = make([]IsoPacket, len(s.Iso))
		for i, p := range s.Iso {
			r.Iso[i] = IsoPacket{Offset: p.Offset, Length: p.Length, Status: status}
		}
		r.ErrorCount = int32(len(r.Iso))
		write(AppendReply(nil, r, s.Dir == DirIn))
	}
	isoDone := func(u *urb, data []byte, done []IsoPacket, err error) {
		if u.ctx.Err() != nil && err != nil {
			return
		}
		if !taken(u) {
			return
		}
		in := u.s.Dir == DirIn
		if err != nil || len(done) != len(u.s.Iso) {
			status := int32(-EIO)
			if errors.Is(err, ErrGone) {
				status = -ENODEV
				stop()
			}
			failIso(u.s, status)
			return
		}
		r := &Reply{Seq: u.s.Seq, NumPackets: u.s.NumPackets, StartFrame: u.s.StartFrame}
		r.Iso = done
		var total uint32
		for i, p := range done {
			if p.Status != 0 {
				r.ErrorCount++
			}
			if in {
				end := uint64(p.Offset) + uint64(p.ActualLength)
				if p.ActualLength > p.Length || end > uint64(len(data)) {
					r.Iso[i].ActualLength, r.Iso[i].Status = 0, -EOVERFLOW
					continue
				}
				r.Data = append(r.Data, data[p.Offset:end]...)
			}
			total += p.ActualLength
		}
		if !in {
			r.Actual = total
		}
		count(func(st *Stats) {
			if in {
				st.BytesIn += uint64(len(r.Data))
			} else {
				st.BytesOut += uint64(total)
			}
		})
		write(AppendReply(nil, r, in))
	}
	start := func(p *pipe, u *urb) {
		select {
		case p.slots <- struct{}{}:
		case <-u.ctx.Done():
			finish(u)
			return
		}
		var packets []IsoPacket
		if u.s.NumPackets > 0 {
			packets = u.s.Iso
		}
		started.Add(1)
		qdev.Start(u.ctx, uint8(u.s.EP), u.s.Dir == DirIn, u.s.Data, int(u.s.Length), packets, func(data []byte, done []IsoPacket, err error) {
			defer started.Done()
			<-p.slots
			finish(u)
			if u.s.NumPackets > 0 {
				isoDone(u, data, done, err)
				return
			}
			if u.ctx.Err() != nil && err != nil {
				return
			}
			complete(u, data, err)
		})
	}
	run := func(p *pipe) {
		defer wg.Done()
		for u := range p.q {
			if u.ctx.Err() != nil {
				finish(u)
				continue
			}
			if queued && u.s.EP != 0 {
				start(p, u)
				continue
			}
			if u.s.NumPackets > 0 {
				var data []byte
				var done []IsoPacket
				var err error
				if idev, ok := dev.(IsoDevice); ok {
					data, done, err = idev.Iso(u.ctx, uint8(u.s.EP), u.s.Dir == DirIn, u.s.Data, u.s.Iso)
				} else {
					err = errors.New("usbip: no isochronous endpoints")
				}
				finish(u)
				isoDone(u, data, done, err)
				continue
			}
			var data []byte
			var err error
			if u.s.EP == 0 {
				data, err = dev.Control(u.ctx, parseSetup(u.s.Setup), u.s.Data)
				if err == nil && u.s.Dir == DirIn && len(data) > int(u.s.Length) {
					data = data[:u.s.Length]
				}
			} else {
				data, err = dev.Transfer(u.ctx, uint8(u.s.EP), u.s.Dir == DirIn, u.s.Data, int(u.s.Length))
			}
			finish(u)
			if u.ctx.Err() != nil && err != nil {
				continue
			}
			complete(u, data, err)
		}
	}
	defer func() {
		mu.Lock()
		for _, p := range pipes {
			close(p.q)
		}
		for _, u := range pending {
			u.cancel()
		}
		mu.Unlock()
		stop()
		wg.Wait()
		started.Wait()
	}()
	for {
		c, err := ReadCommand(conn)
		if err != nil {
			wmu.Lock()
			werr := failed
			wmu.Unlock()
			if werr != nil {
				return werr
			}
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		switch c := c.(type) {
		case *Submit:
			count(func(st *Stats) { st.Submits++ })
			size := len(c.Data)
			if c.Dir == DirIn {
				size = int(c.Length)
			}
			mu.Lock()
			if held+size > MaxPending {
				mu.Unlock()
				if c.NumPackets > 0 {
					failIso(c, -ENOMEM)
				} else {
					write(AppendReply(nil, &Reply{Seq: c.Seq, Status: -ENOMEM, NumPackets: c.NumPackets}, c.Dir == DirIn))
				}
				continue
			}
			held += size
			uctx, cancel := context.WithCancel(ctx)
			u := &urb{s: c, ctx: uctx, cancel: cancel, size: size}
			key := c.EP<<1 | c.Dir
			if c.EP == 0 {
				key = 0
			}
			pending[c.Seq] = u
			p := pipes[key]
			if p == nil {
				p = &pipe{q: make(chan *urb, 4096), slots: make(chan struct{}, QueueDepth)}
				pipes[key] = p
				wg.Add(1)
				go run(p)
			}
			mu.Unlock()
			select {
			case p.q <- u:
			case <-ctx.Done():
				wmu.Lock()
				defer wmu.Unlock()
				return failed
			}
		case *Unlink:
			count(func(st *Stats) { st.Unlinks++ })
			mu.Lock()
			u, live := pending[c.Victim]
			delete(pending, c.Victim)
			mu.Unlock()
			status := int32(0)
			if live {
				u.cancel()
				status = -ECONNRESET
			}
			write(AppendUnlinkReply(nil, c.Seq, status))
		}
	}
}
