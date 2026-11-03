#include <IOKit/IOKitLib.h>
#include <IOKit/serial/IOSerialKeys.h>
#include <IOKit/usb/IOUSBLib.h>
#include <dispatch/dispatch.h>

extern void fevUSBChanged(void);
extern CFMutableDictionaryRef fevkey_matching(void);

static IONotificationPortRef port;

static void drained(void *refcon, io_iterator_t it) {
	io_object_t o;
	while ((o = IOIteratorNext(it)) != 0)
		IOObjectRelease(o);
	if (refcon != NULL)
		fevUSBChanged();
}

static int arm(CFMutableDictionaryRef m, const io_name_t kind) {
	io_iterator_t it = 0;
	if (m == NULL)
		return -1;
	kern_return_t kr = IOServiceAddMatchingNotification(port, kind, m, drained, (void *)1, &it);
	if (kr != KERN_SUCCESS)
		return kr;
	drained(NULL, it);
	return 0;
}

int fevUSBWatch(void) {
	if (port != NULL)
		return 0;
	port = IONotificationPortCreate(kIOMainPortDefault);
	if (port == NULL)
		return -1;
	IONotificationPortSetDispatchQueue(port, dispatch_queue_create("dev.fevom.usb", DISPATCH_QUEUE_SERIAL));
	int r;
	if ((r = arm(IOServiceMatching("IOUSBHostDevice"), kIOFirstMatchNotification)) != 0) return r;
	if ((r = arm(IOServiceMatching("IOUSBHostDevice"), kIOTerminatedNotification)) != 0) return r;
	if ((r = arm(IOServiceMatching(kIOSerialBSDServiceValue), kIOFirstMatchNotification)) != 0) return r;
	if ((r = arm(IOServiceMatching(kIOSerialBSDServiceValue), kIOTerminatedNotification)) != 0) return r;
	if ((r = arm(fevkey_matching(), kIOFirstMatchNotification)) != 0) return r;
	if ((r = arm(fevkey_matching(), kIOTerminatedNotification)) != 0) return r;
	return 0;
}
