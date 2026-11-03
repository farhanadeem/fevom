#import <Foundation/Foundation.h>
#import <IOKit/IOKitLib.h>
#import <IOKit/IOMessage.h>
#import <IOUSBHost/IOUSBHost.h>
#include <CoreFoundation/CoreFoundation.h>
#include <os/lock.h>
#include <unistd.h>
#include <bsm/audit.h>
#include <bsm/audit_session.h>
#include <SystemConfiguration/SystemConfiguration.h>
#include "usb_darwin.h"
#include "_cgo_export.h"

static long long fevusb_num(io_registry_entry_t e, CFStringRef key, int *ok) {
	CFTypeRef v = IORegistryEntryCreateCFProperty(e, key, kCFAllocatorDefault, 0);
	long long n = 0;
	*ok = 0;
	if (v != NULL && CFGetTypeID(v) == CFNumberGetTypeID())
		*ok = CFNumberGetValue((CFNumberRef)v, kCFNumberLongLongType, &n);
	else if (v != NULL && CFGetTypeID(v) == CFBooleanGetTypeID()) {
		n = CFBooleanGetValue((CFBooleanRef)v);
		*ok = 1;
	}
	if (v != NULL)
		CFRelease(v);
	return n;
}

static void fevusb_str(io_registry_entry_t e, CFStringRef key, char *buf, int len) {
	buf[0] = 0;
	CFTypeRef v = IORegistryEntryCreateCFProperty(e, key, kCFAllocatorDefault, 0);
	if (v != NULL && CFGetTypeID(v) == CFStringGetTypeID())
		CFStringGetCString((CFStringRef)v, buf, len, kCFStringEncodingUTF8);
	if (v != NULL)
		CFRelease(v);
}

static io_service_t fevusb_service(uint64_t regid) {
	CFMutableDictionaryRef m = IORegistryEntryIDMatching(regid);
	if (m == NULL)
		return 0;
	return IOServiceGetMatchingService(kIOMainPortDefault, m);
}

int fevusb_info(uint64_t regid, struct fevusb_info *out) {
	memset(out, 0, sizeof *out);
	io_service_t s = fevusb_service(regid);
	if (s == 0)
		return -1;
	int ok;
	out->host_device = IOObjectConformsTo(s, "IOUSBHostDevice");
	out->vendor = (int)fevusb_num(s, CFSTR("idVendor"), &ok);
	out->product = (int)fevusb_num(s, CFSTR("idProduct"), &ok);
	out->location = (uint32_t)fevusb_num(s, CFSTR("locationID"), &ok);
	out->class_ = (int)fevusb_num(s, CFSTR("bDeviceClass"), &ok);
	long long speed = fevusb_num(s, CFSTR("USBSpeed"), &ok);
	if (ok) {
		static const int family[] = {-1, 1, 0, 2, 3, 4, 5};
		speed = speed >= 0 && speed < 7 ? family[speed] : -1;
	} else {
		speed = fevusb_num(s, CFSTR("Device Speed"), &ok);
	}
	out->speed = ok ? (int)speed : -1;
	if (fevusb_num(s, CFSTR("non-removable"), &ok) != 0 && ok)
		out->built_in = 1;
	if (fevusb_num(s, CFSTR("UsbPortType"), &ok) == 2 && ok)
		out->built_in = 1;
	fevusb_str(s, CFSTR("kUSBSerialNumberString"), out->serial, sizeof out->serial);
	fevusb_str(s, CFSTR("kUSBProductString"), out->name, sizeof out->name);
	io_iterator_t it = 0;
	if (IORegistryEntryGetChildIterator(s, kIOServicePlane, &it) == KERN_SUCCESS) {
		io_object_t c;
		while ((c = IOIteratorNext(it)) != 0) {
			if (IOObjectConformsTo(c, "IOUSBHostInterface") && out->ninterfaces < FEVUSB_MAX_IFACES) {
				int i = out->ninterfaces++;
				out->interfaces[i][0] = (uint8_t)fevusb_num(c, CFSTR("bInterfaceClass"), &ok);
				out->interfaces[i][1] = (uint8_t)fevusb_num(c, CFSTR("bInterfaceSubClass"), &ok);
				out->interfaces[i][2] = (uint8_t)fevusb_num(c, CFSTR("bInterfaceProtocol"), &ok);
			}
			IOObjectRelease(c);
		}
		IOObjectRelease(it);
	}
	IOObjectRelease(s);
	return 0;
}

void *fevusb_ask_open(const char *title, const char *message, const char *yes, const char *no, double timeout) {
	CFStringRef t = CFStringCreateWithCString(NULL, title, kCFStringEncodingUTF8);
	CFStringRef m = CFStringCreateWithCString(NULL, message, kCFStringEncodingUTF8);
	CFStringRef y = CFStringCreateWithCString(NULL, yes, kCFStringEncodingUTF8);
	CFStringRef n = CFStringCreateWithCString(NULL, no, kCFStringEncodingUTF8);
	const void *keys[] = {kCFUserNotificationAlertHeaderKey, kCFUserNotificationAlertMessageKey,
		kCFUserNotificationDefaultButtonTitleKey, kCFUserNotificationAlternateButtonTitleKey};
	const void *values[] = {t, m, n, y};
	CFDictionaryRef d = CFDictionaryCreate(NULL, keys, values, 4, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	SInt32 error = 0;
	CFUserNotificationRef note = CFUserNotificationCreate(NULL, timeout, kCFUserNotificationCautionAlertLevel, &error, d);
	CFRelease(d);
	CFRelease(t);
	CFRelease(m);
	CFRelease(y);
	CFRelease(n);
	if (error != 0 && note != NULL) {
		CFRelease(note);
		return NULL;
	}
	return (void *)note;
}

int fevusb_ask_wait(void *note, double timeout) {
	CFOptionFlags response = 0;
	if (CFUserNotificationReceiveResponse((CFUserNotificationRef)note, timeout, &response) != 0)
		return -1;
	return (response & 0x3) == kCFUserNotificationAlternateResponse ? 1 : 0;
}

void fevusb_ask_cancel(void *note) { CFUserNotificationCancel((CFUserNotificationRef)note); }

void fevusb_ask_free(void *note) { CFRelease((CFUserNotificationRef)note); }

@interface FevCaptured : NSObject {
@public
	IOUSBHostDevice *device;
	NSMutableDictionary<NSNumber *, IOUSBHostInterface *> *interfaces;
	os_unfair_lock lock;
	dispatch_queue_t queue;
	int goneFD;
	char note[200];
}
@end

@implementation FevCaptured
@end

static void fevusb_err(NSError *e, char *buf, int len) {
	if (buf == NULL || len <= 0)
		return;
	const char *s = e != nil ? [[e localizedDescription] UTF8String] : "unknown error";
	snprintf(buf, len, "%s", s != NULL ? s : "unknown error");
}

static int fevusb_code(NSError *e) {
	if (e == nil)
		return kIOReturnError;
	return (int)[e code];
}

int fevusb_join_console_session(char *err, int errlen) {
	CFDictionaryRef user = SCDynamicStoreCopyValue(NULL, CFSTR("State:/Users/ConsoleUser"));
	au_asid_t want = AU_DEFAUDITSID;
	if (user != NULL && CFGetTypeID(user) == CFDictionaryGetTypeID()) {
		CFArrayRef info = CFDictionaryGetValue(user, CFSTR("SessionInfo"));
		for (CFIndex i = 0; info != NULL && CFGetTypeID(info) == CFArrayGetTypeID() && i < CFArrayGetCount(info); i++) {
			CFDictionaryRef s = CFArrayGetValueAtIndex(info, i);
			if (CFGetTypeID(s) != CFDictionaryGetTypeID())
				continue;
			CFBooleanRef on = CFDictionaryGetValue(s, CFSTR("kCGSSessionOnConsoleKey"));
			CFNumberRef id = CFDictionaryGetValue(s, CFSTR("kCGSSessionAuditIDKey"));
			if (on == kCFBooleanTrue && id != NULL && CFGetTypeID(id) == CFNumberGetTypeID()) {
				int n = 0;
				CFNumberGetValue(id, kCFNumberIntType, &n);
				want = n;
			}
		}
	}
	if (user != NULL)
		CFRelease(user);
	if (want == AU_DEFAUDITSID) {
		snprintf(err, errlen, "no user is at the console");
		return -1;
	}
	auditinfo_addr_t self;
	if (getaudit_addr(&self, sizeof self) == 0 && self.ai_asid == want)
		return 0;
	mach_port_name_t port = MACH_PORT_NULL;
	kern_return_t kr = audit_session_port(want, &port);
	if (kr != KERN_SUCCESS) {
		snprintf(err, errlen, "the console's audit session %d: %#x", want, kr);
		return -1;
	}
	au_asid_t joined = audit_session_join(port);
	mach_port_deallocate(mach_task_self(), port);
	if (joined != want) {
		snprintf(err, errlen, "joining the console's audit session %d: %s", want, strerror(errno));
		return -1;
	}
	return 0;
}

void *fevusb_capture(uint64_t regid, int gone_fd, char *err, int errlen) {
	@autoreleasepool {
	io_service_t s = fevusb_service(regid);
	if (s == 0) {
		snprintf(err, errlen, "no such device");
		return NULL;
	}
	FevCaptured *c = [[FevCaptured alloc] init];
	c->goneFD = gone_fd;
	c->queue = dispatch_queue_create("dev.fevom.privhelper.usb", DISPATCH_QUEUE_SERIAL);
	c->interfaces = [[NSMutableDictionary alloc] init];
	c->lock = OS_UNFAIR_LOCK_INIT;
	NSError *e = nil;
	int fd = gone_fd;
	c->device = [[IOUSBHostDevice alloc] initWithIOService:s
		options:IOUSBHostObjectInitOptionsDeviceCapture
		queue:c->queue
		error:&e
		interestHandler:^(IOUSBHostObject *o, uint32_t type, void *arg) {
			if (type == kIOMessageServiceIsTerminated) {
				char b = 1;
				write(fd, &b, 1);
			}
		}];
	IOObjectRelease(s);
	if (c->device == nil) {
		fevusb_err(e, err, errlen);
		[c->interfaces release];
		dispatch_release(c->queue);
		[c release];
		return NULL;
	}
	return c;
	}
}

static void fevusb_close_interfaces(FevCaptured *c) {
	for (NSNumber *k in c->interfaces)
		[[c->interfaces objectForKey:k] destroy];
	[c->interfaces removeAllObjects];
}

static void fevusb_open_interfaces(FevCaptured *c) {
	io_iterator_t it = 0;
	if (IORegistryEntryGetChildIterator([c->device ioService], kIOServicePlane, &it) != KERN_SUCCESS)
		return;
	io_object_t child;
	while ((child = IOIteratorNext(it)) != 0) {
		CFTypeRef num = IOObjectConformsTo(child, "IOUSBHostInterface") ? IORegistryEntryCreateCFProperty(child, CFSTR("bInterfaceNumber"), kCFAllocatorDefault, 0) : NULL;
		BOOL open = num != NULL && [c->interfaces objectForKey:(__bridge NSNumber *)num] != nil;
		if (num != NULL)
			CFRelease(num);
		if (IOObjectConformsTo(child, "IOUSBHostInterface") && !open) {
			NSError *e = nil;
			IOUSBHostInterface *i = [[IOUSBHostInterface alloc] initWithIOService:child options:IOUSBHostObjectInitOptionsNone queue:c->queue error:&e interestHandler:nil];
			if (i != nil) {
				[c->interfaces setObject:i forKey:@([i interfaceDescriptor]->bInterfaceNumber)];
				[i release];
			} else {
				io_connect_t conn = 0;
				kern_return_t kr = IOServiceOpen(child, mach_task_self(), 0, &conn);
				if (kr == KERN_SUCCESS)
					IOServiceClose(conn);
				snprintf(c->note, sizeof c->note, "%s (%s %ld; IOServiceOpen %#x)",
					e != nil ? [[e localizedDescription] UTF8String] : "unknown error",
					e != nil ? [[e domain] UTF8String] : "", e != nil ? (long)[e code] : 0L, kr);
			}
		}
		IOObjectRelease(child);
	}
	IOObjectRelease(it);
}

static void fevusb_wait_interfaces(FevCaptured *c, int want, char *err, int errlen) {
	uint64_t t0 = clock_gettime_nsec_np(CLOCK_UPTIME_RAW);
	int n = 0, tries = 0;
	c->note[0] = 0;
	while (tries < 200) {
		tries++;
		os_unfair_lock_lock(&c->lock);
		fevusb_open_interfaces(c);
		n = (int)[c->interfaces count];
		os_unfair_lock_unlock(&c->lock);
		if (n >= want)
			break;
		usleep(10000);
	}
	snprintf(err, errlen, "%d of %d interfaces open after %d tries in %llu ms%s%s", n, want, tries,
		(clock_gettime_nsec_np(CLOCK_UPTIME_RAW) - t0) / 1000000, c->note[0] ? "; the last refusal: " : "", c->note);
}

static IOUSBHostPipe *fevusb_find_pipe(FevCaptured *c, uint8_t address, int *iface) {
	for (NSNumber *k in c->interfaces) {
		NSError *e = nil;
		IOUSBHostPipe *p = [[c->interfaces objectForKey:k] copyPipeWithAddress:address error:&e];
		if (p != nil) {
			*iface = [k intValue];
			return p;
		}
	}
	return nil;
}

void *fevusb_copy_pipe(void *h, uint8_t address, int *iface) {
	@autoreleasepool {
	FevCaptured *c = (FevCaptured *)h;
	os_unfair_lock_lock(&c->lock);
	IOUSBHostPipe *p = fevusb_find_pipe(c, address, iface);
	if (p == nil) {
		fevusb_open_interfaces(c);
		p = fevusb_find_pipe(c, address, iface);
	}
	os_unfair_lock_unlock(&c->lock);
	return p;
	}
}

void fevusb_pipe_release(void *p) { [(IOUSBHostPipe *)p release]; }

void fevusb_pipe_abort(void *p) {
	NSError *e = nil;
	[(IOUSBHostPipe *)p abortWithOption:IOUSBHostAbortOptionAsynchronous error:&e];
}

int fevusb_pipe_clear_stall(void *p) {
	NSError *e = nil;
	if (![(IOUSBHostPipe *)p clearStallWithError:&e])
		return fevusb_code(e);
	return 0;
}

static NSMutableData *fevusb_buffer(FevCaptured *c, int len) {
	NSError *e = nil;
	NSMutableData *buf = [[c->device ioDataWithCapacity:len error:&e] retain];
	if (buf == nil)
		buf = [[NSMutableData alloc] initWithLength:len];
	return buf;
}

int fevusb_enqueue(void *h, void *pipe, uint64_t id, int in, const uint8_t *data, int len, char *err, int errlen) {
	@autoreleasepool {
	FevCaptured *c = (FevCaptured *)h;
	NSMutableData *buf = nil;
	if (len > 0) {
		buf = fevusb_buffer(c, len);
		if (!in)
			memcpy([buf mutableBytes], data, len);
	}
	NSError *e = nil;
	BOOL ok = [(IOUSBHostPipe *)pipe enqueueIORequestWithData:buf completionTimeout:0 error:&e completionHandler:^(IOReturn status, NSUInteger done) {
		fevusbDone(id, (uint32_t)status, (uint64_t)done, buf != nil ? [buf mutableBytes] : NULL, len);
	}];
	[buf release];
	if (!ok) {
		fevusb_err(e, err, errlen);
		return fevusb_code(e);
	}
	return 0;
	}
}

int fevusb_enqueue_iso(void *h, void *pipe, uint64_t id, int in, const uint8_t *data, int len, int npackets, const uint32_t *lengths, char *err, int errlen) {
	@autoreleasepool {
	FevCaptured *c = (FevCaptured *)h;
	NSMutableData *buf = fevusb_buffer(c, len > 0 ? len : 1);
	if (!in && len > 0)
		memcpy([buf mutableBytes], data, len);
	IOUSBHostIsochronousTransaction *list = calloc(npackets, sizeof *list);
	uint32_t off = 0;
	for (int i = 0; i < npackets; i++) {
		list[i].requestCount = lengths[i];
		list[i].offset = off;
		off += lengths[i];
	}
	NSError *e = nil;
	BOOL ok = [(IOUSBHostPipe *)pipe enqueueIORequestWithData:buf transactionList:list transactionListCount:npackets
		firstFrameNumber:0 options:IOUSBHostIsochronousTransferOptionsNone error:&e
		completionHandler:^(IOReturn status, IOUSBHostIsochronousTransaction *done) {
			uint32_t *actuals = calloc(npackets, sizeof *actuals);
			int32_t *statuses = calloc(npackets, sizeof *statuses);
			for (int i = 0; i < npackets; i++) {
				actuals[i] = done[i].completeCount;
				statuses[i] = done[i].status;
			}
			fevusbIsoDone(id, (uint32_t)status, [buf mutableBytes], len, actuals, statuses, npackets);
			free(actuals);
			free(statuses);
			free(list);
		}];
	[buf release];
	if (!ok) {
		free(list);
		fevusb_err(e, err, errlen);
		return fevusb_code(e);
	}
	return 0;
	}
}

int fevusb_control(void *h, const uint8_t setup[8], uint8_t *data, int len, int *actual, char *err, int errlen) {
	@autoreleasepool {
	FevCaptured *c = (FevCaptured *)h;
	*actual = 0;
	uint8_t type = setup[0], req = setup[1];
	uint16_t value = setup[2] | setup[3] << 8, index = setup[4] | setup[5] << 8;
	NSError *e = nil;
	if (type == 0x00 && req == 0x09) {
		os_unfair_lock_lock(&c->lock);
		fevusb_close_interfaces(c);
		os_unfair_lock_unlock(&c->lock);
		if (![c->device configureWithValue:value matchInterfaces:NO error:&e]) {
			fevusb_err(e, err, errlen);
			return fevusb_code(e);
		}
		const IOUSBConfigurationDescriptor *cd = value != 0 ? [c->device configurationDescriptor] : NULL;
		fevusb_wait_interfaces(c, cd != NULL ? cd->bNumInterfaces : 0, err, errlen);
		return 0;
	}
	if (type == 0x01 && req == 0x0b) {
		os_unfair_lock_lock(&c->lock);
		IOUSBHostInterface *i = [[c->interfaces objectForKey:@(index)] retain];
		os_unfair_lock_unlock(&c->lock);
		if (i == nil) {
			snprintf(err, errlen, "no interface %u", index);
			return kIOReturnBadArgument;
		}
		BOOL ok = [i selectAlternateSetting:value error:&e];
		[i release];
		if (!ok) {
			fevusb_err(e, err, errlen);
			return fevusb_code(e);
		}
		return 0;
	}
	IOUSBDeviceRequest r = {type, req, value, index, (uint16_t)len};
	NSMutableData *buf = nil;
	if (len > 0)
		buf = [NSMutableData dataWithBytes:data length:len];
	NSUInteger done = 0;
	BOOL ok = [c->device sendDeviceRequest:r data:buf bytesTransferred:&done completionTimeout:5.0 error:&e];
	if (!ok) {
		fevusb_err(e, err, errlen);
		return fevusb_code(e);
	}
	if (buf != nil && (type & 0x80) != 0 && done > 0)
		memcpy(data, [buf bytes], done < (NSUInteger)len ? done : (NSUInteger)len);
	*actual = (int)done;
	return 0;
	}
}

void fevusb_abort(void *h) {
	FevCaptured *c = (FevCaptured *)h;
	NSError *e = nil;
	[c->device abortDeviceRequestsWithOption:IOUSBHostAbortOptionAsynchronous error:&e];
}

void fevusb_release(void *h) {
	@autoreleasepool {
	FevCaptured *c = (FevCaptured *)h;
	for (NSNumber *k in c->interfaces)
		[[c->interfaces objectForKey:k] destroy];
	[c->interfaces release];
	[c->device destroy];
	[c->device release];
	dispatch_release(c->queue);
	[c release];
	}
}
