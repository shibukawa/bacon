// LD_PRELOAD logger for /dev/dxg ioctls. Used under WSL2 to record what the
// GPU libraries ask for, as a reference for bacon's implementation.
// DXGTRACE=<file> selects the output (default stderr).
#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <stdarg.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/syscall.h>
#include <unistd.h>

static FILE *out;
static void hex(const char *tag, const void *p, unsigned n) {
	const uint32_t *w = p;
	if (n > 256) n = 256;
	fprintf(out, "  %s", tag);
	for (unsigned i = 0; i < n / 4; i++) fprintf(out, " %x", w[i]);
	fprintf(out, "\n");
}

int ioctl(int fd, unsigned long cmd, ...) {
	va_list ap;
	va_start(ap, cmd);
	void *arg = va_arg(ap, void *);
	va_end(ap);
	if (((cmd >> 8) & 0xff) != 0x47) return syscall(SYS_ioctl, fd, cmd, arg);
	if (!out) {
		char *f = getenv("DXGTRACE");
		out = f ? fopen(f, "a") : stderr;
		setvbuf(out, 0, _IOLBF, 0);
	}
	unsigned nr = cmd & 0xff, size = (cmd >> 16) & 0x3fff;
	unsigned char in[1024];
	memcpy(in, arg, size < sizeof in ? size : sizeof in);
	int r = syscall(SYS_ioctl, fd, cmd, arg), e = errno;
	flockfile(out);
	fprintf(out, "ioctl %#x size %u = %d errno %d\n", nr, size, r, r < 0 ? e : 0);
	hex("in ", in, size);
	if (memcmp(in, arg, size < sizeof in ? size : sizeof in)) hex("out", arg, size);
	if (nr == 0x09) { // queryadapterinfo: adapter, type, data pointer, size
		uint32_t *w = arg;
		hex("data", *(void **)(w + 2), w[4]);
	}
	if (nr == 0x06) { // createallocation: each allocation_info2
		uint32_t *w = arg;
		uint64_t info = *(uint64_t *)(w + 12);
		for (unsigned i = 0; i < w[11] && i < 4; i++) {
			uint32_t *a = (uint32_t *)(info + i * 96);
			hex("info", a, 96);
			if (a[6]) hex("priv", *(void **)(a + 4), a[6]);
		}
	}
	if (nr == 0x0d) { // escape: driver private data
		uint32_t *w = arg;
		hex("priv", *(void **)(w + 4), w[6]);
	}
	funlockfile(out);
	errno = e;
	return r;
}
