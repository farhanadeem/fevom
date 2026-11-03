package usbip

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"testing"
)

func TestASubmitRoundTripsThroughTheWire(t *testing.T) {
	s := &Submit{Seq: 7, DevID: 0x10002, Dir: DirOut, EP: 2, Flags: ZeroPacket, Length: 5, Data: []byte("hello"), Setup: [8]byte{1, 2, 3, 4, 5, 6, 7, 8}}
	b := AppendSubmit(nil, s)
	if len(b) != HeaderLen+5 || binary.BigEndian.Uint32(b) != CmdSubmit {
		t.Fatalf("wire %x", b)
	}
	c, err := ReadCommand(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	got := c.(*Submit)
	if got.Seq != 7 || got.DevID != 0x10002 || got.EP != 2 || string(got.Data) != "hello" || got.Setup != s.Setup || got.Flags != ZeroPacket {
		t.Fatalf("decoded %+v", got)
	}
}

func TestAPeerThatBreaksTheFormatIsRefused(t *testing.T) {
	for name, s := range map[string]*Submit{
		"endpoint 16":      {EP: 16, Dir: DirIn},
		"direction 2":      {Dir: 2},
		"a huge transfer":  {Dir: DirIn, Length: MaxTransfer + 1},
		"too many packets": {Dir: DirIn, NumPackets: MaxIsoPackets + 1},
	} {
		if _, err := ReadCommand(bytes.NewReader(AppendSubmit(nil, s))); !errors.Is(err, ErrProtocol) {
			t.Errorf("%s: %v", name, err)
		}
	}
	b := AppendSubmit(nil, &Submit{Dir: DirIn, Length: 8})
	binary.BigEndian.PutUint32(b, 9)
	if _, err := ReadCommand(bytes.NewReader(b)); !errors.Is(err, ErrProtocol) {
		t.Errorf("command 9: %v", err)
	}
	b = AppendSubmit(nil, &Submit{Dir: DirIn, Length: 100, NumPackets: 1, Iso: []IsoPacket{{Offset: 90, Length: 20}}})
	if _, err := ReadCommand(bytes.NewReader(b)); !errors.Is(err, ErrProtocol) {
		t.Errorf("packet past the buffer: %v", err)
	}
}

func TestAReplyCarriesDataOnlyForIN(t *testing.T) {
	in := AppendReply(nil, &Reply{Seq: 3, Data: []byte("abc")}, true)
	out := AppendReply(nil, &Reply{Seq: 4, Actual: 512}, false)
	if len(in) != HeaderLen+3 || len(out) != HeaderLen || binary.BigEndian.Uint32(out[24:]) != 512 {
		t.Fatalf("in %d bytes, out %d", len(in), len(out))
	}
	_, r, err := ReadReply(bytes.NewReader(in), func(uint32) (bool, int32) { return true, 0 })
	if err != nil || string(r.Data) != "abc" {
		t.Fatalf("%+v %v", r, err)
	}
}

type isoDev struct{}

func (isoDev) Control(context.Context, Setup, []byte) ([]byte, error) { return nil, ErrStall }
func (isoDev) Transfer(context.Context, uint8, bool, []byte, int) ([]byte, error) {
	return nil, ErrStall
}
func (isoDev) Iso(_ context.Context, ep uint8, in bool, out []byte, packets []IsoPacket) ([]byte, []IsoPacket, error) {
	done := make([]IsoPacket, len(packets))
	var data []byte
	if in {
		data = make([]byte, packets[len(packets)-1].Offset+packets[len(packets)-1].Length)
	}
	for i, p := range packets {
		done[i] = IsoPacket{Offset: p.Offset, Length: p.Length, ActualLength: p.Length}
		if in {
			done[i].ActualLength = p.Length / 2
			for j := uint32(0); j < p.Length/2; j++ {
				data[p.Offset+j] = byte(i)
			}
		}
	}
	return data, done, nil
}

func TestIsochronousPacketsComeBackPacked(t *testing.T) {
	host, dev := net.Pipe()
	defer host.Close()
	go Serve(dev, isoDev{}, nil)
	packets := []IsoPacket{{Offset: 0, Length: 8}, {Offset: 8, Length: 8}, {Offset: 16, Length: 4}}
	host.Write(AppendSubmit(nil, &Submit{Seq: 1, Dir: DirIn, EP: 3, Length: 20, NumPackets: 3, Iso: packets}))
	_, r, err := ReadReply(host, func(uint32) (bool, int32) { return true, 0 })
	if err != nil || r.Status != 0 || len(r.Iso) != 3 {
		t.Fatalf("iso in: %+v %v", r, err)
	}
	if !bytes.Equal(r.Data, []byte{0, 0, 0, 0, 1, 1, 1, 1, 2, 2}) || r.Iso[1].ActualLength != 4 || r.Iso[2].Offset != 16 {
		t.Errorf("iso in: data %v packets %+v", r.Data, r.Iso)
	}
	host.Write(AppendSubmit(nil, &Submit{Seq: 2, Dir: DirOut, EP: 4, Length: 8, NumPackets: 2, Data: make([]byte, 8), Iso: []IsoPacket{{Length: 4}, {Offset: 4, Length: 4}}}))
	_, r, err = ReadReply(host, func(uint32) (bool, int32) { return false, 0 })
	if err != nil || r.Status != 0 || r.Actual != 8 || len(r.Iso) != 2 {
		t.Errorf("iso out: %+v %v", r, err)
	}

	host2, dev2 := net.Pipe()
	defer host2.Close()
	go Serve(dev2, struct{ Device }{isoDev{}}, nil)
	host2.Write(AppendSubmit(nil, &Submit{Seq: 1, Dir: DirIn, EP: 3, Length: 8, NumPackets: 1, Iso: []IsoPacket{{Length: 8}}}))
	_, r, err = ReadReply(host2, func(uint32) (bool, int32) { return true, 0 })
	if err != nil || r.Status != -EIO || len(r.Iso) != 1 || r.Iso[0].Status != -EIO || r.ErrorCount != 1 {
		t.Errorf("no iso device: %+v %v", r, err)
	}
}
