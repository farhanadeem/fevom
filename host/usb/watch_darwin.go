package usb

/*
#cgo LDFLAGS: -framework IOKit -framework CoreFoundation
int fevUSBWatch(void);
*/
import "C"

import (
	"fmt"
	"sync"
)

var watchers struct {
	sync.Mutex
	armed bool
	next  int
	fns   map[int]func()
}

//export fevUSBChanged
func fevUSBChanged() {
	watchers.Lock()
	var fns []func()
	for _, f := range watchers.fns {
		fns = append(fns, f)
	}
	watchers.Unlock()
	for _, f := range fns {
		f()
	}
}

func watch(changed func()) (func(), error) {
	watchers.Lock()
	defer watchers.Unlock()
	if !watchers.armed {
		if r := C.fevUSBWatch(); r != 0 {
			return nil, fmt.Errorf("IOKit's USB notifications: %#x", uint32(r))
		}
		watchers.armed = true
		watchers.fns = map[int]func(){}
	}
	watchers.next++
	n := watchers.next
	watchers.fns[n] = changed
	return func() {
		watchers.Lock()
		delete(watchers.fns, n)
		watchers.Unlock()
	}, nil
}
