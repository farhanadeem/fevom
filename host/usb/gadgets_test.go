package usb

import (
	"context"
	"encoding/binary"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestTheStandInsPtyEchoes(t *testing.T) {
	g, err := NewGadgets("pty")
	if err != nil {
		t.Fatal(err)
	}
	ports := g.SerialPorts()
	if len(ports) != 2 || ports[0].Name != "cu.fevtest" || ports[1].Kind != "tty" || ports[0].Path != ports[1].Path {
		t.Fatalf("ports %+v", ports)
	}
	if l, _ := g.List(); len(l) != 0 {
		t.Errorf("a USB device for the pty: %+v", l)
	}
	f, err := os.OpenFile(ports[0].Path, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tm, _ := unix.IoctlGetTermios(int(f.Fd()), unix.TIOCGETA)
	tm.Lflag &^= unix.ICANON | unix.ECHO
	tm.Oflag &^= unix.OPOST
	unix.IoctlSetTermios(int(f.Fd()), unix.TIOCSETA, tm)
	f.Write([]byte("ping"))
	f.SetReadDeadline(time.Now().Add(3 * time.Second))
	got := make([]byte, 4)
	n, err := f.Read(got)
	if err != nil || string(got[:n]) != "ping" {
		t.Errorf("read back %q %v", got[:n], err)
	}
}

func TestTheStandInsKeyIsForwardedOnly(t *testing.T) {
	g, err := NewGadgets("acm,fido")
	if err != nil {
		t.Fatal(err)
	}
	l, _ := g.List()
	if len(l) != 2 || l[1].ID != "14200000" || !l[1].FIDO {
		t.Fatalf("list %+v", l)
	}
	if _, err := g.Open(context.Background(), l[1]); err == nil {
		t.Error("the software key was passed through")
	}
	keys := g.Keys()
	if len(keys) != 1 || keys[0].ID != "14200000" || len(keys[0].Info.Descriptor) == 0 {
		t.Fatalf("keys %+v", keys)
	}
	k, err := g.OpenKey(keys[0])
	if err != nil {
		t.Fatal(err)
	}
	init := make([]byte, 64)
	binary.BigEndian.PutUint32(init, 0xffffffff)
	init[4], init[6] = 0x86, 8
	copy(init[7:], "nonce-01")
	if err := k.Send(init); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	r, err := k.Recv(ctx)
	if err != nil || r[4] != 0x86 || string(r[7:15]) != "nonce-01" {
		t.Fatalf("CTAPHID_INIT's answer % x %v", r, err)
	}
	if err := g.Unplug("14200000"); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Recv(ctx); err == nil || ctx.Err() != nil {
		t.Errorf("an open outlived the unplug: %v", err)
	}
	if keys := g.Keys(); len(keys) != 0 {
		t.Errorf("an unplugged key is listed: %+v", keys)
	}
	k.Close()
}

func TestGadgetKeyReportsReachEveryOpen(t *testing.T) {
	g, err := NewGadgets("fido")
	if err != nil {
		t.Fatal(err)
	}
	keys := g.Keys()
	if len(keys) != 1 {
		t.Fatalf("keys %+v", keys)
	}
	old, err := g.OpenKey(keys[0])
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	waiting := make(chan struct{})
	first := make(chan []byte, 1)
	go func() {
		close(waiting)
		r, _ := old.Recv(ctx)
		first <- r
	}()
	<-waiting
	time.Sleep(50 * time.Millisecond)
	k, err := g.OpenKey(keys[0])
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	init := make([]byte, 64)
	binary.BigEndian.PutUint32(init, 0xffffffff)
	init[4], init[6] = 0x86, 8
	copy(init[7:], "nonce-02")
	if err := k.Send(init); err != nil {
		t.Fatal(err)
	}
	r, err := k.Recv(ctx)
	if err != nil || string(r[7:15]) != "nonce-02" {
		t.Fatalf("the open that asked: % x %v", r, err)
	}
	if r := <-first; string(r[7:15]) != "nonce-02" {
		t.Errorf("the other open: % x", r)
	}
}
