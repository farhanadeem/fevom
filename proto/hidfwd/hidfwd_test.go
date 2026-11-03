package hidfwd

import (
	"bytes"
	"errors"
	"testing"
)

func TestTheInfoFrameCarriesTheKeysDescriptor(t *testing.T) {
	var b bytes.Buffer
	in := Info{Name: "key", Vendor: 0x1050, Product: 0x0407, Descriptor: FIDODescriptor}
	if err := WriteInfo(&b, in); err != nil {
		t.Fatal(err)
	}
	typ, p, err := ReadFrame(&b)
	if err != nil || typ != InfoFrame {
		t.Fatalf("%q %v", typ, err)
	}
	out, err := ParseInfo(p)
	if err != nil || out.Vendor != in.Vendor || !bytes.Equal(out.Descriptor, FIDODescriptor) {
		t.Fatalf("%+v %v", out, err)
	}
	if _, err := ParseInfo([]byte(`{"name":"no descriptor"}`)); err == nil {
		t.Fatal("an Info with no descriptor parsed")
	}
	if _, _, err := ReadFrame(bytes.NewReader([]byte{'X', 0, 0})); !errors.Is(err, ErrFrame) {
		t.Fatalf("type X: %v", err)
	}
}
