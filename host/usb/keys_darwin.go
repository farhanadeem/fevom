package usb

/*
#cgo LDFLAGS: -framework IOKit -framework CoreFoundation
#include <stdlib.h>
#include "keys_darwin.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"runtime/cgo"
	"sync"
	"unsafe"

	"fev/host/usb/fido"
	"fev/proto/hidfwd"
)

const maxKeys = 16

func Keys() []KeyDevice {
	buf := make([]C.struct_fevkey_info, maxKeys)
	n := int(C.fevkey_list(&buf[0], C.int(len(buf))))
	var out []KeyDevice
	for i := 0; i < n && i < len(buf); i++ {
		k := &buf[i]
		if k.descriptor_len <= 0 {
			continue
		}
		id := fmt.Sprintf("hid-%x", uint64(k.regid))
		if k.location != 0 {
			id = DeviceID(uint32(k.location))
		}
		out = append(out, KeyDevice{ID: id, RegistryID: uint64(k.regid), Info: hidfwd.Info{
			Name: C.GoString(&k.name[0]), Vendor: uint32(k.vendor), Product: uint32(k.product), Version: uint32(k.version),
			Serial: C.GoString(&k.serial[0]), Descriptor: C.GoBytes(unsafe.Pointer(&k.descriptor[0]), k.descriptor_len),
		}})
	}
	sortKeys(out)
	return out
}

type macKey struct {
	info hidfwd.Info
	k    *C.struct_fevkey
	h    cgo.Handle
	in   chan []byte
	gone chan struct{}
	once sync.Once
	mu   sync.Mutex
}

func OpenKey(d KeyDevice) (fido.Key, error) {
	m := &macKey{info: d.Info, in: make(chan []byte, 256), gone: make(chan struct{})}
	m.h = cgo.NewHandle(m)
	var e C.int
	k := C.fevkey_open(C.uint64_t(d.RegistryID), C.uintptr_t(m.h), &e)
	if k == nil {
		m.h.Delete()
		return nil, fmt.Errorf("the security key %s could not be opened: IOKit error %#x", d.ID, uint32(e))
	}
	m.k = k
	return m, nil
}

//export fevKeyInput
func fevKeyInput(h C.uintptr_t, report *C.uint8_t, n C.long) {
	m := cgo.Handle(h).Value().(*macKey)
	r := C.GoBytes(unsafe.Pointer(report), C.int(n))
	select {
	case m.in <- r:
	case <-m.gone:
	}
}

//export fevKeyRemoved
func fevKeyRemoved(h C.uintptr_t) {
	m := cgo.Handle(h).Value().(*macKey)
	m.once.Do(func() { close(m.gone) })
}

func (m *macKey) Info() hidfwd.Info { return m.info }

func (m *macKey) Send(r []byte) error {
	if len(r) == 0 {
		return errors.New("fido: an empty report")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.k == nil {
		return errors.New("fido: the key is closed")
	}
	if rc := C.fevkey_send(m.k, (*C.uint8_t)(unsafe.Pointer(&r[0])), C.long(len(r))); rc != 0 {
		return fmt.Errorf("fido: the key refused a report: IOKit error %#x", uint32(rc))
	}
	return nil
}

func (m *macKey) Recv(ctx context.Context) ([]byte, error) {
	select {
	case r := <-m.in:
		return r, nil
	case <-m.gone:
		return nil, errors.New("fido: the key is gone")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *macKey) Close() error {
	m.once.Do(func() { close(m.gone) })
	m.mu.Lock()
	k := m.k
	m.k = nil
	m.mu.Unlock()
	if k != nil {
		C.fevkey_close(k)
		m.h.Delete()
	}
	return nil
}
