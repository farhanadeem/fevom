#pragma once
#include <stdint.h>

int fevusb_unmount(uint64_t regid, int timeout_s, char *err, int errlen);
