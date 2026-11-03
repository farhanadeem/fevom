#include <IOKit/IOKitLib.h>
#include <IOKit/hid/IOHIDDevice.h>
#include <IOKit/hid/IOHIDKeys.h>
#include <CoreFoundation/CoreFoundation.h>
#include <dispatch/dispatch.h>
#include <stdlib.h>
#include <string.h>
#include "keys_darwin.h"

extern void fevKeyInput(uintptr_t handle, uint8_t *report, long n);
extern void fevKeyRemoved(uintptr_t handle);

static long long fevkey_num(io_registry_entry_t e, CFStringRef key, int parents) {
	CFTypeRef v = IORegistryEntrySearchCFProperty(e, kIOServicePlane, key, NULL,
		parents ? (kIORegistryIterateRecursively | kIORegistryIterateParents) : 0);
	long long n = 0;
	if (v != NULL && CFGetTypeID(v) == CFNumberGetTypeID())
		CFNumberGetValue((CFNumberRef)v, kCFNumberLongLongType, &n);
	if (v != NULL)
		CFRelease(v);
	return n;
}

static void fevkey_str(io_registry_entry_t e, CFStringRef key, char *buf, int len) {
	buf[0] = 0;
	CFTypeRef v = IORegistryEntryCreateCFProperty(e, key, kCFAllocatorDefault, 0);
	if (v != NULL && CFGetTypeID(v) == CFStringGetTypeID())
		CFStringGetCString((CFStringRef)v, buf, len, kCFStringEncodingUTF8);
	if (v != NULL)
		CFRelease(v);
}

CFMutableDictionaryRef fevkey_matching(void) {
	CFMutableDictionaryRef m = IOServiceMatching(kIOHIDDeviceKey);
	if (m == NULL)
		return NULL;
	int page = 0xf1d0;
	CFNumberRef n = CFNumberCreate(kCFAllocatorDefault, kCFNumberIntType, &page);
	CFMutableDictionaryRef props = CFDictionaryCreateMutable(kCFAllocatorDefault, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	CFDictionarySetValue(props, CFSTR(kIOHIDPrimaryUsagePageKey), n);
	CFDictionarySetValue(m, CFSTR(kIOPropertyMatchKey), props);
	CFRelease(props);
	CFRelease(n);
	return m;
}

int fevkey_list(struct fevkey_info *out, int max) {
	io_iterator_t it = 0;
	CFMutableDictionaryRef m = fevkey_matching();
	if (m == NULL || IOServiceGetMatchingServices(kIOMainPortDefault, m, &it) != KERN_SUCCESS)
		return -1;
	int n = 0;
	io_object_t o;
	while ((o = IOIteratorNext(it)) != 0) {
		if (n < max) {
			struct fevkey_info *k = &out[n];
			memset(k, 0, sizeof *k);
			IORegistryEntryGetRegistryEntryID(o, &k->regid);
			k->location = (uint32_t)fevkey_num(o, CFSTR(kIOHIDLocationIDKey), 1);
			k->vendor = (uint32_t)fevkey_num(o, CFSTR(kIOHIDVendorIDKey), 0);
			k->product = (uint32_t)fevkey_num(o, CFSTR(kIOHIDProductIDKey), 0);
			k->version = (uint32_t)fevkey_num(o, CFSTR(kIOHIDVersionNumberKey), 0);
			fevkey_str(o, CFSTR(kIOHIDProductKey), k->name, sizeof k->name);
			fevkey_str(o, CFSTR(kIOHIDSerialNumberKey), k->serial, sizeof k->serial);
			CFTypeRef d = IORegistryEntryCreateCFProperty(o, CFSTR(kIOHIDReportDescriptorKey), kCFAllocatorDefault, 0);
			if (d != NULL && CFGetTypeID(d) == CFDataGetTypeID() && CFDataGetLength(d) <= (CFIndex)sizeof k->descriptor) {
				k->descriptor_len = (int)CFDataGetLength(d);
				memcpy(k->descriptor, CFDataGetBytePtr(d), k->descriptor_len);
			}
			if (d != NULL)
				CFRelease(d);
			n++;
		}
		IOObjectRelease(o);
	}
	IOObjectRelease(it);
	return n;
}

struct fevkey {
	IOHIDDeviceRef dev;
	uintptr_t handle;
	dispatch_queue_t queue;
	dispatch_semaphore_t cancelled;
	uint8_t buf[64];
};

static void fevkey_input(void *ctx, IOReturn r, void *sender, IOHIDReportType type, uint32_t id, uint8_t *report, CFIndex len) {
	struct fevkey *k = ctx;
	if (r == kIOReturnSuccess)
		fevKeyInput(k->handle, report, len);
}

static void fevkey_removed(void *ctx, IOReturn r, void *sender) {
	struct fevkey *k = ctx;
	fevKeyRemoved(k->handle);
}

struct fevkey *fevkey_open(uint64_t regid, uintptr_t handle, int *err) {
	CFMutableDictionaryRef m = IORegistryEntryIDMatching(regid);
	io_service_t s = m == NULL ? 0 : IOServiceGetMatchingService(kIOMainPortDefault, m);
	if (s == 0) {
		*err = kIOReturnNotFound;
		return NULL;
	}
	IOHIDDeviceRef d = IOHIDDeviceCreate(kCFAllocatorDefault, s);
	IOObjectRelease(s);
	if (d == NULL) {
		*err = kIOReturnNoDevice;
		return NULL;
	}
	IOReturn r = IOHIDDeviceOpen(d, kIOHIDOptionsTypeNone);
	if (r != kIOReturnSuccess) {
		CFRelease(d);
		*err = r;
		return NULL;
	}
	struct fevkey *k = calloc(1, sizeof *k);
	k->dev = d;
	k->handle = handle;
	k->queue = dispatch_queue_create("dev.fevom.key", DISPATCH_QUEUE_SERIAL);
	k->cancelled = dispatch_semaphore_create(0);
	IOHIDDeviceRegisterInputReportCallback(d, k->buf, sizeof k->buf, fevkey_input, k);
	IOHIDDeviceRegisterRemovalCallback(d, fevkey_removed, k);
	IOHIDDeviceSetDispatchQueue(d, k->queue);
	dispatch_semaphore_t sem = k->cancelled;
	IOHIDDeviceSetCancelHandler(d, ^{ dispatch_semaphore_signal(sem); });
	IOHIDDeviceActivate(d);
	return k;
}

int fevkey_send(struct fevkey *k, const uint8_t *p, long n) {
	return IOHIDDeviceSetReport(k->dev, kIOHIDReportTypeOutput, 0, p, n);
}

void fevkey_close(struct fevkey *k) {
	IOHIDDeviceCancel(k->dev);
	dispatch_semaphore_wait(k->cancelled, DISPATCH_TIME_FOREVER);
	IOHIDDeviceClose(k->dev, kIOHIDOptionsTypeNone);
	CFRelease(k->dev);
	dispatch_release(k->cancelled);
	dispatch_release(k->queue);
	free(k);
}
