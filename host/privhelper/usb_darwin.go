package privhelper

/*
#cgo LDFLAGS: -framework IOUSBHost -framework Foundation -framework IOKit -framework CoreFoundation -framework DiskArbitration -framework SystemConfiguration -lbsm
#include <stdlib.h>
#include "usb_darwin.h"
#include "unmount_darwin.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
	"unsafe"

	"fev/proto/usbip"
)

type DarwinUSB struct{}

var usbSpeeds = map[int]string{0: "low", 1: "full", 2: "high", 3: "super", 4: "super-plus", 5: "super-plus-x2"}

func (DarwinUSB) Device(registryID uint64) (USBDevice, error) {
	var info C.struct_fevusb_info
	if C.fevusb_info(C.uint64_t(registryID), &info) != 0 {
		return USBDevice{}, errors.New("the entry is not in the I/O Registry")
	}
	d := USBDevice{
		HostDevice: info.host_device != 0, Vendor: uint16(info.vendor), Product: uint16(info.product),
		Location: uint32(info.location), Class: uint8(info.class_), BuiltIn: info.built_in != 0,
		Serial: C.GoString(&info.serial[0]), Name: C.GoString(&info.name[0]), Speed: usbSpeeds[int(info.speed)],
	}
	for i := 0; i < int(info.ninterfaces); i++ {
		d.Interfaces = append(d.Interfaces, [3]uint8{uint8(info.interfaces[i][0]), uint8(info.interfaces[i][1]), uint8(info.interfaces[i][2])})
	}
	return d, nil
}

func (DarwinUSB) Ask(ctx context.Context, title, message, yes, no string) (bool, error) {
	timeout := usbAskTimeout
	if d, ok := ctx.Deadline(); ok {
		timeout = time.Until(d)
	}
	ct, cm, cy, cn := C.CString(title), C.CString(message), C.CString(yes), C.CString(no)
	defer C.free(unsafe.Pointer(ct))
	defer C.free(unsafe.Pointer(cm))
	defer C.free(unsafe.Pointer(cy))
	defer C.free(unsafe.Pointer(cn))
	note := C.fevusb_ask_open(ct, cm, cy, cn, C.double(timeout.Seconds()))
	if note == nil {
		return false, errNoConsole
	}
	defer C.fevusb_ask_free(note)
	cancelled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		C.fevusb_ask_cancel(note)
		close(cancelled)
	})
	r := C.fevusb_ask_wait(note, C.double(timeout.Seconds()+5))
	if !stop() {
		<-cancelled
		return false, ctx.Err()
	}
	switch r {
	case 1:
		return true, nil
	case 0:
		return false, nil
	}
	return false, errNoConsole
}

const unmountBound = 30

func (DarwinUSB) Unmount(registryID uint64) error {
	buf := make([]byte, 512)
	if C.fevusb_unmount(C.uint64_t(registryID), unmountBound, (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf))) != 0 {
		return errors.New(C.GoString((*C.char)(unsafe.Pointer(&buf[0]))))
	}
	return nil
}

func (DarwinUSB) Capture(registryID uint64) (CapturedUSB, error) {
	var jbuf [256]C.char
	if C.fevusb_join_console_session(&jbuf[0], C.int(len(jbuf))) != 0 {
		return nil, errors.New(C.GoString(&jbuf[0]))
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	var buf [256]C.char
	h := C.fevusb_capture(C.uint64_t(registryID), C.int(w.Fd()), &buf[0], C.int(len(buf)))
	if h == nil {
		r.Close()
		w.Close()
		return nil, errors.New(C.GoString(&buf[0]))
	}
	gone := make(chan struct{})
	go func() {
		var b [1]byte
		r.Read(b[:])
		close(gone)
	}()
	return newCapturedDevice(&macHost{h: h, goneR: r, goneW: w}, gone), nil
}

type macHost struct {
	h            unsafe.Pointer
	goneR, goneW *os.File
}

func (m *macHost) control(s usbip.Setup, data []byte) (int, uint32, string) {
	setup := [8]C.uint8_t{C.uint8_t(s.RequestType), C.uint8_t(s.Request), C.uint8_t(s.Value), C.uint8_t(s.Value >> 8),
		C.uint8_t(s.Index), C.uint8_t(s.Index >> 8), C.uint8_t(s.Length), C.uint8_t(s.Length >> 8)}
	buf := make([]byte, len(data)+1)
	copy(buf, data)
	var actual C.int
	var msg [256]C.char
	r := C.fevusb_control(m.h, &setup[0], (*C.uint8_t)(unsafe.Pointer(&buf[0])), C.int(len(data)), &actual, &msg[0], C.int(len(msg)))
	copy(data, buf[:len(data)])
	return int(actual), uint32(r), C.GoString(&msg[0])
}

func (m *macHost) abortControl() { C.fevusb_abort(m.h) }

func (m *macHost) pipe(address uint8) (usbPipe, int, error) {
	var iface C.int
	p := C.fevusb_copy_pipe(m.h, C.uint8_t(address), &iface)
	if p == nil {
		return nil, 0, fmt.Errorf("no endpoint %#x in the configuration", address)
	}
	return &macPipe{dev: m.h, p: p}, int(iface), nil
}

func (m *macHost) release() {
	C.fevusb_release(m.h)
	m.goneW.Close()
	m.goneR.Close()
}

type macPipe struct {
	dev, p unsafe.Pointer
}

var macRequests = struct {
	sync.Mutex
	next uint64
	reqs map[uint64]*usbReq
}{reqs: map[uint64]*usbReq{}}

func (p *macPipe) enqueue(r *usbReq) error {
	macRequests.Lock()
	macRequests.next++
	id := macRequests.next
	macRequests.reqs[id] = r
	macRequests.Unlock()
	in := C.int(0)
	if r.in {
		in = 1
	}
	var msg [256]C.char
	var rc C.int
	if r.packets == nil {
		buf := make([]byte, len(r.out)+1)
		copy(buf, r.out)
		rc = C.fevusb_enqueue(p.dev, p.p, C.uint64_t(id), in, (*C.uint8_t)(unsafe.Pointer(&buf[0])), C.int(r.length), &msg[0], C.int(len(msg)))
	} else {
		total := 0
		lengths := make([]C.uint32_t, len(r.packets))
		for i, pk := range r.packets {
			lengths[i] = C.uint32_t(pk.Length)
			total = max(total, int(pk.Offset+pk.Length))
		}
		buf := make([]byte, len(r.out)+1)
		copy(buf, r.out)
		rc = C.fevusb_enqueue_iso(p.dev, p.p, C.uint64_t(id), in, (*C.uint8_t)(unsafe.Pointer(&buf[0])), C.int(total), C.int(len(r.packets)), &lengths[0], &msg[0], C.int(len(msg)))
	}
	if rc != 0 {
		macRequests.Lock()
		delete(macRequests.reqs, id)
		macRequests.Unlock()
		return fmt.Errorf("IOUSBHost: %s (IOReturn %#x)", C.GoString(&msg[0]), uint32(rc))
	}
	return nil
}

func (p *macPipe) abort()             { C.fevusb_pipe_abort(p.p) }
func (p *macPipe) clearStall() uint32 { return uint32(C.fevusb_pipe_clear_stall(p.p)) }
func (p *macPipe) release()           { C.fevusb_pipe_release(p.p) }

func takeRequest(id C.uint64_t) *usbReq {
	macRequests.Lock()
	defer macRequests.Unlock()
	r := macRequests.reqs[uint64(id)]
	delete(macRequests.reqs, uint64(id))
	return r
}

//export fevusbDone
func fevusbDone(id C.uint64_t, status C.uint32_t, n C.uint64_t, data unsafe.Pointer, length C.int) {
	r := takeRequest(id)
	if r == nil {
		return
	}
	res := usbResult{status: uint32(status), n: int(n)}
	if r.in && data != nil && n > 0 {
		res.data = C.GoBytes(data, C.int(min(int(n), int(length))))
	}
	r.q.completed(r, res)
}

//export fevusbIsoDone
func fevusbIsoDone(id C.uint64_t, status C.uint32_t, data unsafe.Pointer, length C.int, actuals *C.uint32_t, statuses *C.int32_t, npackets C.int) {
	r := takeRequest(id)
	if r == nil {
		return
	}
	res := usbResult{status: uint32(status)}
	a := unsafe.Slice(actuals, int(npackets))
	st := unsafe.Slice(statuses, int(npackets))
	for i := range a {
		res.packets = append(res.packets, usbip.IsoPacket{ActualLength: uint32(a[i]), Status: int32(st[i])})
		res.n += int(a[i])
	}
	if r.in && data != nil && length > 0 {
		res.data = C.GoBytes(data, length)
	}
	r.q.completed(r, res)
}
