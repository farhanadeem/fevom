package serialfwd

import (
	"bytes"
	"errors"
	"testing"
)

func TestAFrameRoundTripsAndABadOneIsRefused(t *testing.T) {
	var b bytes.Buffer
	WriteFrame(&b, Data, []byte("abc"))
	typ, p, err := ReadFrame(&b)
	if err != nil || typ != Data || string(p) != "abc" {
		t.Fatalf("%q %q %v", typ, p, err)
	}
	if _, _, err := ReadFrame(bytes.NewReader([]byte{'Z', 0, 0, 0})); !errors.Is(err, ErrFrame) {
		t.Fatalf("type Z: %v", err)
	}
	if _, _, err := ReadFrame(bytes.NewReader([]byte{Data, 0xff, 0xff, 0xff})); !errors.Is(err, ErrFrame) {
		t.Fatalf("16 MiB frame: %v", err)
	}
	if err := WriteFrame(&b, Data, make([]byte, MaxFrame+1)); !errors.Is(err, ErrFrame) {
		t.Fatalf("an oversized write: %v", err)
	}
}

func TestTermiosKeepsItsSpeedByCodeOrByNumber(t *testing.T) {
	t2 := Termios2{Cflag: 0x1007 | LCS8, Lflag: LICANON, Ispeed: 1, Ospeed: 1}
	t2.CC[LVMIN] = 1
	got, err := ParseTermios2(t2.Marshal())
	if err != nil || got != t2 {
		t.Fatalf("%+v %v", got, err)
	}
	if t2.Speed() != 921600 {
		t.Fatalf("B921600 is %d", t2.Speed())
	}
	t2.Cflag = t2.Cflag&^LCBAUD | LBOTHER
	t2.Ospeed = 250000
	if t2.Speed() != 250000 {
		t.Fatalf("BOTHER is %d", t2.Speed())
	}
	if _, err := ParseTermios2(make([]byte, TermiosLen-1)); err == nil {
		t.Fatal("a short termios parsed")
	}
}
