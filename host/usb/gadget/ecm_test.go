package gadget

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"net"
	"testing"

	"fev/proto/usbip"
)

func TestTheEthernetAdaptersFarEndAnswersARPAndPing(t *testing.T) {
	g := NewECM(usbip.SpeedHigh)
	e := g.Function.(*ECM)
	ctx := context.Background()
	if d, err := g.Control(ctx, usbip.Setup{RequestType: 0x80, Request: reqGetDescriptor, Value: dtString<<8 | 4}, nil); err != nil || string(d[2:]) != string(str(HostMAC)[2:]) {
		t.Errorf("string 4: % x %v", d, err)
	}
	host := net.HardwareAddr{0x02, 0xfe, 0, 0, 0, 2}
	me := net.IPv4(192, 0, 2, 2).To4()
	arp := append(append([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, host...), 0x08, 0x06,
		0, 1, 8, 0, 6, 4, 0, 1)
	arp = append(append(append(arp, host...), me...), 0, 0, 0, 0, 0, 0)
	arp = append(arp, 192, 0, 2, 1)
	if _, err := g.Transfer(ctx, 2, false, arp, 0); err != nil {
		t.Fatal(err)
	}
	r, err := g.Transfer(ctx, 1, true, nil, 1514)
	if err != nil || binary.BigEndian.Uint16(r[20:]) != 2 || !bytes.Equal(r[0:6], host) || !bytes.Equal(r[22:28], e.MAC) || !net.IP(r[28:32]).Equal(e.Addr) {
		t.Fatalf("ARP reply % x %v", r, err)
	}
	ip := []byte{0x45, 0, 0, 28, 0, 1, 0, 0, 64, 1, 0, 0, 192, 0, 2, 2, 192, 0, 2, 1}
	binary.BigEndian.PutUint16(ip[10:], checksum(ip))
	icmp := []byte{8, 0, 0, 0, 0x12, 0x34, 0, 1}
	binary.BigEndian.PutUint16(icmp[2:], checksum(icmp))
	ping := append(append(append(append([]byte{}, e.MAC...), host...), 0x08, 0x00), append(ip, icmp...)...)
	g.Transfer(ctx, 2, false, ping, 0)
	r, _ = g.Transfer(ctx, 1, true, nil, 1514)
	rip := r[14:]
	if rip[20] != 0 || checksum(rip[:20]) != 0 || checksum(rip[20:28]) != 0 || !net.IP(rip[16:20]).Equal(me) {
		t.Errorf("echo reply % x", r)
	}
	g.Transfer(ctx, 2, false, append(append([]byte{}, e.MAC...), host...), 0)
	if e.Echoes != 1 || len(e.frames) != 0 {
		t.Errorf("echoes %d, frames %d", e.Echoes, len(e.frames))
	}
	if n, _ := g.Transfer(ctx, 3, true, nil, 16); len(n) != 8 || n[1] != 0 || n[2] != 1 {
		t.Errorf("the first notification % x", n)
	}
}

func TestTheAR9271RecordsItsFirmwareDownload(t *testing.T) {
	g, a := NewAR9271()
	ctx := context.Background()
	fw := bytes.Repeat([]byte{0xa5, 0x5a}, 4096+100)
	for off := 0; off < len(fw); off += 4096 {
		chunk := fw[off:min(off+4096, len(fw))]
		if _, err := g.Control(ctx, usbip.Setup{RequestType: 0x40, Request: 0x30, Value: uint16((0x501000 + off) >> 8)}, chunk); err != nil {
			t.Fatal(err)
		}
	}
	if sum, _ := a.Firmware(); sum != "" {
		t.Error("the firmware was said before the download was complete")
	}
	if _, err := g.Control(ctx, usbip.Setup{RequestType: 0x40, Request: 0x30, Value: 0x5010}, fw[:16]); err == nil {
		t.Error("a chunk out of order was taken")
	}
	g.Control(ctx, usbip.Setup{RequestType: 0x40, Request: 0x31, Value: 0x9030}, nil)
	want := sha256.Sum256(fw)
	if sum, n := a.Firmware(); sum != hex.EncodeToString(want[:]) || n != len(fw) {
		t.Errorf("firmware %s %d", sum, n)
	}
}
