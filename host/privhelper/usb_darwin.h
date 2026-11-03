#pragma once
#include <stdint.h>

#define FEVUSB_MAX_IFACES 32

struct fevusb_info {
	int host_device;
	int vendor, product;
	uint32_t location;
	int class_;
	int speed;
	int built_in;
	char serial[256];
	char name[256];
	int ninterfaces;
	uint8_t interfaces[FEVUSB_MAX_IFACES][3];
};

int fevusb_info(uint64_t regid, struct fevusb_info *out);
void *fevusb_ask_open(const char *title, const char *message, const char *yes, const char *no, double timeout);
int fevusb_ask_wait(void *note, double timeout);
void fevusb_ask_cancel(void *note);
void fevusb_ask_free(void *note);
int fevusb_join_console_session(char *err, int errlen);
void *fevusb_capture(uint64_t regid, int gone_fd, char *err, int errlen);
int fevusb_control(void *h, const uint8_t setup[8], uint8_t *data, int len, int *actual, char *err, int errlen);
void fevusb_abort(void *h);
void *fevusb_copy_pipe(void *h, uint8_t address, int *iface);
void fevusb_pipe_release(void *p);
void fevusb_pipe_abort(void *p);
int fevusb_pipe_clear_stall(void *p);
int fevusb_enqueue(void *h, void *pipe, uint64_t id, int in, const uint8_t *data, int len, char *err, int errlen);
int fevusb_enqueue_iso(void *h, void *pipe, uint64_t id, int in, const uint8_t *data, int len, int npackets, const uint32_t *lengths, char *err, int errlen);
void fevusb_release(void *h);
