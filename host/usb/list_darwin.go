package usb

/*
#cgo LDFLAGS: -framework IOKit -framework CoreFoundation
#include <IOKit/IOKitLib.h>
#include <IOKit/serial/IOSerialKeys.h>
#include <CoreFoundation/CoreFoundation.h>
#include <stdlib.h>

static long long numProp(io_registry_entry_t e, const char *key, int *ok) {
	CFStringRef k = CFStringCreateWithCString(NULL, key, kCFStringEncodingUTF8);
	CFTypeRef v = IORegistryEntryCreateCFProperty(e, k, NULL, 0);
	CFRelease(k);
	long long n = 0;
	*ok = 0;
	if (v && CFGetTypeID(v) == CFNumberGetTypeID()) {
		*ok = CFNumberGetValue((CFNumberRef)v, kCFNumberLongLongType, &n);
	} else if (v && CFGetTypeID(v) == CFBooleanGetTypeID()) {
		n = CFBooleanGetValue((CFBooleanRef)v);
		*ok = 1;
	}
	if (v) CFRelease(v);
	return n;
}

static int strProp(io_registry_entry_t e, const char *key, int parents, char *buf, int len) {
	CFStringRef k = CFStringCreateWithCString(NULL, key, kCFStringEncodingUTF8);
	CFTypeRef v = IORegistryEntrySearchCFProperty(e, kIOServicePlane, k, NULL, parents ? (kIORegistryIterateRecursively | kIORegistryIterateParents) : 0);
	CFRelease(k);
	int ok = 0;
	if (v && CFGetTypeID(v) == CFStringGetTypeID())
		ok = CFStringGetCString((CFStringRef)v, buf, len, kCFStringEncodingUTF8);
	if (v) CFRelease(v);
	return ok;
}

static long long parentNum(io_registry_entry_t e, const char *key, int *ok) {
	CFStringRef k = CFStringCreateWithCString(NULL, key, kCFStringEncodingUTF8);
	CFTypeRef v = IORegistryEntrySearchCFProperty(e, kIOServicePlane, k, NULL, kIORegistryIterateRecursively | kIORegistryIterateParents);
	CFRelease(k);
	long long n = 0;
	*ok = 0;
	if (v && CFGetTypeID(v) == CFNumberGetTypeID())
		*ok = CFNumberGetValue((CFNumberRef)v, kCFNumberLongLongType, &n);
	if (v) CFRelease(v);
	return n;
}

static io_iterator_t matching(const char *cls) {
	io_iterator_t it = 0;
	IOServiceGetMatchingServices(kIOMainPortDefault, IOServiceMatching(cls), &it);
	return it;
}

static io_iterator_t children(io_registry_entry_t e) {
	io_iterator_t it = 0;
	IORegistryEntryGetChildIterator(e, kIOServicePlane, &it);
	return it;
}

static int className(io_object_t o, char *buf) { return IOObjectGetClass(o, buf) == KERN_SUCCESS; }

static unsigned long long entryID(io_registry_entry_t e) {
	uint64_t id = 0;
	IORegistryEntryGetRegistryEntryID(e, &id);
	return id;
}
*/
import "C"

import (
	"sort"
	"strings"
	"unsafe"
)

type Device struct {
	ID             string     `json:"id"`
	RegistryID     uint64     `json:"registry_id"`
	Location       uint32     `json:"location"`
	Vendor         uint16     `json:"vendor"`
	Product        uint16     `json:"product"`
	VendorName     string     `json:"vendor_name,omitempty"`
	ProductName    string     `json:"product_name,omitempty"`
	Serial         string     `json:"serial,omitempty"`
	Speed          string     `json:"speed"`
	Class          uint8      `json:"class"`
	SubClass       uint8      `json:"sub_class"`
	Protocol       uint8      `json:"protocol"`
	Address        int        `json:"address,omitempty"`
	BCDDevice      uint16     `json:"bcd_device,omitempty"`
	Configurations int        `json:"configurations,omitempty"`
	Interfaces     [][3]uint8 `json:"interfaces"`
	Drivers        []string   `json:"drivers,omitempty"`
	Hub            bool       `json:"hub,omitempty"`
	BuiltIn        bool       `json:"built_in,omitempty"`
	SerialPorts    []string   `json:"serial_ports,omitempty"`
	FIDO           bool       `json:"fido,omitempty"`
}

func num(e C.io_registry_entry_t, key string) (int64, bool) {
	k := C.CString(key)
	defer C.free(unsafe.Pointer(k))
	var ok C.int
	n := C.numProp(e, k, &ok)
	return int64(n), ok != 0
}

func str(e C.io_registry_entry_t, key string, parents bool) string {
	k := C.CString(key)
	defer C.free(unsafe.Pointer(k))
	buf := make([]byte, 512)
	p := C.int(0)
	if parents {
		p = 1
	}
	if C.strProp(e, k, p, (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf))) == 0 {
		return ""
	}
	return C.GoString((*C.char)(unsafe.Pointer(&buf[0])))
}

func class(o C.io_object_t) string {
	buf := make([]byte, 128)
	if C.className(o, (*C.char)(unsafe.Pointer(&buf[0]))) == 0 {
		return ""
	}
	return C.GoString((*C.char)(unsafe.Pointer(&buf[0])))
}

func matching(cls string) C.io_iterator_t {
	c := C.CString(cls)
	defer C.free(unsafe.Pointer(c))
	return C.matching(c)
}

func parentNum(e C.io_registry_entry_t, key string, ok *C.int) int64 {
	k := C.CString(key)
	defer C.free(unsafe.Pointer(k))
	return int64(C.parentNum(e, k, ok))
}

func each(it C.io_iterator_t, f func(C.io_object_t)) {
	if it == 0 {
		return
	}
	defer C.IOObjectRelease(it)
	for {
		o := C.IOIteratorNext(it)
		if o == 0 {
			return
		}
		f(o)
		C.IOObjectRelease(o)
	}
}

func speedName(prop string, v int64) string {
	if prop == "USBSpeed" {
		return map[int64]string{1: "full", 2: "low", 3: "high", 4: "super", 5: "super-plus", 6: "super-plus-x2"}[v]
	}
	return map[int64]string{0: "low", 1: "full", 2: "high", 3: "super", 4: "super-plus", 5: "super-plus-x2"}[v]
}

func List() ([]Device, error) {
	out := []Device{}
	byLoc := map[uint32]int{}
	each(matching("IOUSBHostDevice"), func(o C.io_object_t) {
		e := C.io_registry_entry_t(o)
		d := Device{RegistryID: uint64(C.entryID(e))}
		if v, ok := num(e, "locationID"); ok {
			d.Location = uint32(v)
		}
		if v, ok := num(e, "idVendor"); ok {
			d.Vendor = uint16(v)
		}
		if v, ok := num(e, "idProduct"); ok {
			d.Product = uint16(v)
		}
		if v, ok := num(e, "bDeviceClass"); ok {
			d.Class = uint8(v)
		}
		if v, ok := num(e, "bDeviceSubClass"); ok {
			d.SubClass = uint8(v)
		}
		if v, ok := num(e, "bDeviceProtocol"); ok {
			d.Protocol = uint8(v)
		}
		if v, ok := num(e, "USB Address"); ok {
			d.Address = int(v)
		}
		if v, ok := num(e, "bcdDevice"); ok {
			d.BCDDevice = uint16(v)
		}
		if v, ok := num(e, "bNumConfigurations"); ok {
			d.Configurations = int(v)
		}
		d.Hub = d.Class == 9
		if v, ok := num(e, "USBSpeed"); ok {
			d.Speed = speedName("USBSpeed", v)
		} else if v, ok := num(e, "Device Speed"); ok {
			d.Speed = speedName("Device Speed", v)
		}
		d.VendorName = str(e, "kUSBVendorString", false)
		d.ProductName = str(e, "kUSBProductString", false)
		d.Serial = str(e, "kUSBSerialNumberString", false)
		if v, ok := num(e, "non-removable"); ok && v != 0 {
			d.BuiltIn = true
		}
		if t, ok := num(e, "UsbPortType"); ok && t == 2 {
			d.BuiltIn = true
		}
		d.ID = DeviceID(d.Location)
		each(C.children(e), func(c C.io_object_t) {
			cls := class(c)
			if cls == "IOUSBHostInterface" {
				ce := C.io_registry_entry_t(c)
				var ic [3]uint8
				if v, ok := num(ce, "bInterfaceClass"); ok {
					ic[0] = uint8(v)
				}
				if v, ok := num(ce, "bInterfaceSubClass"); ok {
					ic[1] = uint8(v)
				}
				if v, ok := num(ce, "bInterfaceProtocol"); ok {
					ic[2] = uint8(v)
				}
				d.Interfaces = append(d.Interfaces, ic)
				each(C.children(ce), func(g C.io_object_t) { d.Drivers = append(d.Drivers, class(g)) })
			} else if cls != "" && cls != "IOUSBHostDevice" {
				d.Drivers = append(d.Drivers, cls)
			}
		})
		byLoc[d.Location] = len(out)
		out = append(out, d)
	})
	each(matching(C.kIOSerialBSDServiceValue), func(o C.io_object_t) {
		e := C.io_registry_entry_t(o)
		path := str(e, C.kIOCalloutDeviceKey, false)
		var ok C.int
		loc := parentNum(e, "locationID", &ok)
		if i, found := byLoc[uint32(loc)]; ok != 0 && found && path != "" {
			out[i].SerialPorts = append(out[i].SerialPorts, path)
		}
	})
	each(matching("IOHIDDevice"), func(o C.io_object_t) {
		e := C.io_registry_entry_t(o)
		if page, ok := num(e, "PrimaryUsagePage"); !ok || page != 0xf1d0 {
			return
		}
		var ok C.int
		loc := parentNum(e, "locationID", &ok)
		if i, found := byLoc[uint32(loc)]; ok != 0 && found {
			out[i].FIDO = true
		}
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Location < out[j].Location })
	return out, nil
}

type SerialPort struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Kind string `json:"kind"`
}

func SerialPorts() []SerialPort {
	var out []SerialPort
	each(matching(C.kIOSerialBSDServiceValue), func(o C.io_object_t) {
		e := C.io_registry_entry_t(o)
		for _, k := range []struct{ key, kind string }{{C.kIOCalloutDeviceKey, "callout"}, {C.kIODialinDeviceKey, "tty"}} {
			if p := str(e, k.key, false); p != "" {
				out = append(out, SerialPort{Name: strings.TrimPrefix(p, "/dev/"), Path: p, Kind: k.kind})
			}
		}
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
