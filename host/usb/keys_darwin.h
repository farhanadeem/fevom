#include <stdint.h>

struct fevkey_info {
	uint64_t regid;
	uint32_t location;
	uint32_t vendor, product, version;
	char name[128], serial[64];
	uint8_t descriptor[4096];
	int descriptor_len;
};

struct fevkey;

int fevkey_list(struct fevkey_info *out, int max);
struct fevkey *fevkey_open(uint64_t regid, uintptr_t handle, int *err);
int fevkey_send(struct fevkey *k, const uint8_t *p, long n);
void fevkey_close(struct fevkey *k);
