#include <IOKit/IOKitLib.h>
#include <IOKit/storage/IOMedia.h>
#include <IOKit/IOBSD.h>
#include <DiskArbitration/DiskArbitration.h>
#include <dispatch/dispatch.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include "unmount_darwin.h"

struct fevusb_wait {
	dispatch_semaphore_t done;
	int status;
	char err[256];
};

static void unmounted(DADiskRef disk, DADissenterRef dissenter, void *ctx) {
	struct fevusb_wait *w = ctx;
	if (dissenter != NULL) {
		w->status = DADissenterGetStatus(dissenter);
		CFStringRef why = DADissenterGetStatusString(dissenter);
		const char *bsd = DADiskGetBSDName(disk);
		if (why == NULL || !CFStringGetCString(why, w->err, sizeof w->err, kCFStringEncodingUTF8))
			snprintf(w->err, sizeof w->err, "%s is in use (DiskArbitration status %#x)", bsd ? bsd : "a volume", w->status);
	}
	dispatch_semaphore_signal(w->done);
}

int fevusb_unmount(uint64_t regid, int timeout_s, char *err, int errlen) {
	err[0] = 0;
	CFMutableDictionaryRef m = IORegistryEntryIDMatching(regid);
	io_service_t dev = m == NULL ? 0 : IOServiceGetMatchingService(kIOMainPortDefault, m);
	if (dev == 0) {
		snprintf(err, errlen, "the device is gone");
		return -1;
	}
	io_iterator_t it = 0;
	if (IORegistryEntryCreateIterator(dev, kIOServicePlane, kIORegistryIterateRecursively, &it) != KERN_SUCCESS) {
		IOObjectRelease(dev);
		snprintf(err, errlen, "its I/O Registry entries could not be read");
		return -1;
	}
	DASessionRef session = NULL;
	dispatch_queue_t q = NULL;
	int rc = 0;
	io_object_t o;
	while (rc == 0 && (o = IOIteratorNext(it)) != 0) {
		if (IOObjectConformsTo(o, kIOMediaClass)) {
			CFTypeRef whole = IORegistryEntryCreateCFProperty(o, CFSTR(kIOMediaWholeKey), kCFAllocatorDefault, 0);
			CFTypeRef bsd = IORegistryEntryCreateCFProperty(o, CFSTR(kIOBSDNameKey), kCFAllocatorDefault, 0);
			char name[64];
			if (whole == kCFBooleanTrue && bsd != NULL && CFGetTypeID(bsd) == CFStringGetTypeID() &&
			    CFStringGetCString(bsd, name, sizeof name, kCFStringEncodingUTF8)) {
				if (session == NULL) {
					session = DASessionCreate(kCFAllocatorDefault);
					q = dispatch_queue_create("dev.fevom.usb.unmount", DISPATCH_QUEUE_SERIAL);
					DASessionSetDispatchQueue(session, q);
				}
				DADiskRef disk = DADiskCreateFromBSDName(kCFAllocatorDefault, session, name);
				if (disk != NULL) {
					struct fevusb_wait *w = calloc(1, sizeof *w);
					w->done = dispatch_semaphore_create(0);
					DADiskUnmount(disk, kDADiskUnmountOptionWhole, unmounted, w);
					if (dispatch_semaphore_wait(w->done, dispatch_time(DISPATCH_TIME_NOW, (int64_t)timeout_s * NSEC_PER_SEC)) != 0) {
						snprintf(err, errlen, "%s did not unmount within %d s", name, timeout_s);
						rc = -1;
					} else {
						if (w->status != 0) {
							snprintf(err, errlen, "%s", w->err);
							rc = -1;
						}
						dispatch_release(w->done);
						free(w);
					}
					CFRelease(disk);
				}
			}
			if (whole != NULL) CFRelease(whole);
			if (bsd != NULL) CFRelease(bsd);
		}
		IOObjectRelease(o);
	}
	IOObjectRelease(it);
	IOObjectRelease(dev);
	if (session != NULL) {
		DASessionSetDispatchQueue(session, NULL);
		CFRelease(session);
		dispatch_release(q);
	}
	return rc;
}
