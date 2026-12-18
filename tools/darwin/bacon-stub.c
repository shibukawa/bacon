// bacon-stub is the process that guest code runs in when bacon runs it
// natively, without Hypervisor.framework (internal/vm/stub_darwin_arm64.go).
// It hands its task port to bacon, which maps guest memory into it and
// creates its threads, and then waits to be killed. Its own code stays out
// of the way: nothing here runs while guest code does (but for libSystem's
// signal trampoline, which calls bacon's fault handler).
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
#include <signal.h>
#include <stdint.h>
#include <string.h>
#include <unistd.h>

// Faults come to a handler that bacon writes at this address (above where
// guest memory goes; internal/vm/stub_sig_darwin_arm64.go), on an
// alternate stack that each thread sets up. They are cheaper than Mach
// exceptions. The hello message's ID tells bacon that this stub has it.
#define FAULT_HANDLER 0x7F0000000100ULL
#define HELLO 0x0BAC1

typedef struct {
	mach_msg_header_t h;
	mach_msg_body_t b;
	mach_msg_port_descriptor_t task;
} hello;

int main(void) {
	struct sigaction sa;
	memset(&sa, 0, sizeof sa);
	sa.sa_sigaction = (void (*)(int, siginfo_t *, void *))(uintptr_t)FAULT_HANDLER;
	sa.sa_flags = SA_SIGINFO | SA_ONSTACK;
	if (sigaction(SIGSEGV, &sa, 0) != 0 || sigaction(SIGBUS, &sa, 0) != 0)
		return 12;
	mach_port_t bootstrap;
	if (task_get_bootstrap_port(mach_task_self(), &bootstrap) != KERN_SUCCESS)
		return 10;
	hello m = {0};
	m.h.msgh_bits = MACH_MSGH_BITS_SET(MACH_MSG_TYPE_COPY_SEND, 0, 0, MACH_MSGH_BITS_COMPLEX);
	m.h.msgh_size = sizeof m;
	m.h.msgh_remote_port = bootstrap;
	m.h.msgh_id = HELLO;
	m.b.msgh_descriptor_count = 1;
	m.task.name = mach_task_self();
	m.task.disposition = MACH_MSG_TYPE_COPY_SEND;
	m.task.type = MACH_MSG_PORT_DESCRIPTOR;
	if (mach_msg(&m.h, MACH_SEND_MSG, sizeof m, 0, MACH_PORT_NULL, MACH_MSG_TIMEOUT_NONE, MACH_PORT_NULL) != MACH_MSG_SUCCESS)
		return 11;
	for (;;)
		pause();
}
