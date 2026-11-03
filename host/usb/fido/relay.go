package fido

import (
	"context"
	"io"
	"sync"

	"fev/proto/hidfwd"
)

func Relay(conn io.ReadWriteCloser, key Key) error {
	var wmu sync.Mutex
	send := func(typ byte, p []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		return hidfwd.WriteFrame(conn, typ, p)
	}
	wmu.Lock()
	err := hidfwd.WriteInfo(conn, key.Info())
	wmu.Unlock()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			r, err := key.Recv(ctx)
			if err != nil {
				if ctx.Err() == nil {
					send(hidfwd.ClosedFrame, nil)
					conn.Close()
				}
				return
			}
			if send(hidfwd.Report, r) != nil {
				return
			}
		}
	}()
	for {
		typ, p, err := hidfwd.ReadFrame(conn)
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if typ == hidfwd.Report {
			if err := key.Send(p); err != nil {
				return err
			}
		}
	}
}
