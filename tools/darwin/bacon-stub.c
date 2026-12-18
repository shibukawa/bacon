// bacon-stub is the process that guest code runs in when bacon runs it
// natively, without Hypervisor.framework (internal/vm/stub_darwin_arm64.go).
// It hands its task port to bacon, which maps guest memory into it and
// creates its threads, and then waits to be killed. Its own code stays out
// of the way: nothing here runs while guest code does.
//
// Build (bacon looks for it next to its executable, or at BACON_STUB):
//
//	cc -O2 -Wl,-platform_version,macos,11.0,12.0 -o bacon-stub bacon-stub.c
//	codesign -f -s - --entitlements tools/darwin/stub.entitlements bacon-stub
//
// The old SDK version makes the kernel keep x18 for all its threads (Linux
// code uses x18 freely); on macOS 26.4 and later, threads can ask for that
// themselves (os_set_custom_x18_abi_enabled, with the entitlement).
#include <mach/mach.h>
#include <unistd.h>

typedef struct {
	mach_msg_header_t h;
	mach_msg_body_t b;
	mach_msg_port_descriptor_t task;
} hello;

int main(void) {
	mach_port_t bootstrap;
	if (task_get_bootstrap_port(mach_task_self(), &bootstrap) != KERN_SUCCESS)
		return 10;
	hello m = {0};
	m.h.msgh_bits = MACH_MSGH_BITS_SET(MACH_MSG_TYPE_COPY_SEND, 0, 0, MACH_MSGH_BITS_COMPLEX);
	m.h.msgh_size = sizeof m;
	m.h.msgh_remote_port = bootstrap;
	m.h.msgh_id = 0x0BAC0;
	m.b.msgh_descriptor_count = 1;
	m.task.name = mach_task_self();
	m.task.disposition = MACH_MSG_TYPE_COPY_SEND;
	m.task.type = MACH_MSG_PORT_DESCRIPTOR;
	if (mach_msg(&m.h, MACH_SEND_MSG, sizeof m, 0, MACH_PORT_NULL, MACH_MSG_TIMEOUT_NONE, MACH_PORT_NULL) != MACH_MSG_SUCCESS)
		return 11;
	for (;;)
		pause();
}
