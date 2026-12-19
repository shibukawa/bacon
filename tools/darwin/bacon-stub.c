// bacon-stub is the process that guest code runs in when bacon runs it
// natively, without Hypervisor.framework (internal/vm/stub_darwin_arm64.go).
// It hands its task port to bacon, which maps guest memory into it and
// creates its threads, and then waits. Its own code stays out of the way:
// nothing here runs while guest code does.
//
// Build (bacon looks for it next to its executable, or at BACON_STUB):
//
//	cc -O2 -Wl,-platform_version,macos,11.0,12.0 -o bacon-stub bacon-stub.c
//	codesign -f -s - --entitlements tools/darwin/stub.entitlements bacon-stub
//
// The old SDK version makes the kernel keep x18 for all its threads (Linux
// code uses x18 freely); on macOS 26.4 and later, threads can ask for that
// themselves (os_set_custom_x18_abi_enabled, with the entitlement).
//
// Guest code runs here with the user's rights, and can reach the code of
// the stub, dyld and libSystem, which make macOS system calls. So before it
// hands over its task port, the stub puts itself in a sandbox that
// allows nothing (Seatbelt): what the guest's threads need, bacon does from
// outside through the task port, and the threads only send messages to the
// ports bacon gave them, wait (ulock) and set their TLS register, which no
// sandbox stops. The stub ends when bacon does: it waits for the death of
// the port bacon gave it at its start.
#include <mach/mach.h>
#include <sandbox.h>
#include <stdlib.h>
#include <unistd.h>

#pragma clang diagnostic ignored "-Wdeprecated-declarations" // sandbox_init

// libsystem_sandbox; 1 if pid is in a sandbox (operation NULL, no filter).
int sandbox_check(pid_t pid, const char *operation, int type, ...);

typedef struct {
	mach_msg_header_t h;
	mach_msg_body_t b;
	mach_msg_port_descriptor_t task;
} hello;

int main(void) {
	mach_port_t self = mach_task_self(), bootstrap;
	if (task_get_bootstrap_port(self, &bootstrap) != KERN_SUCCESS)
		return 10;
	// Told when bacon's port dies: when bacon kills the stub, or ends.
	mach_port_t notify, prev;
	if (mach_port_allocate(self, MACH_PORT_RIGHT_RECEIVE, &notify) != KERN_SUCCESS ||
	    mach_port_request_notification(self, bootstrap, MACH_NOTIFY_DEAD_NAME, 0, notify,
	                                   MACH_MSG_TYPE_MAKE_SEND_ONCE, &prev) != KERN_SUCCESS)
		return 12;
	// Confined before bacon has the task port, so before any of its threads
	// can run: sending to a port it already holds needs no rights.
	// A sandbox cannot be put inside another: if bacon's process is
	// confined (internal/lockdown), the stub is already in its sandbox,
	// whose profile gives the stub (by its path) as little as this one.
	char *err = NULL;
	if (sandbox_check(getpid(), NULL, 0) != 1 && sandbox_init("(version 1)\n(deny default)\n", 0, &err) != 0)
		return 13;
	hello m = {0};
	m.h.msgh_bits = MACH_MSGH_BITS_SET(MACH_MSG_TYPE_COPY_SEND, 0, 0, MACH_MSGH_BITS_COMPLEX);
	m.h.msgh_size = sizeof m;
	m.h.msgh_remote_port = bootstrap;
	m.h.msgh_id = 0x0BAC0;
	m.b.msgh_descriptor_count = 1;
	m.task.name = self;
	m.task.disposition = MACH_MSG_TYPE_COPY_SEND;
	m.task.type = MACH_MSG_PORT_DESCRIPTOR;
	if (mach_msg(&m.h, MACH_SEND_MSG, sizeof m, 0, MACH_PORT_NULL, MACH_MSG_TIMEOUT_NONE, MACH_PORT_NULL) != MACH_MSG_SUCCESS)
		return 11;
	for (;;) {
		struct {
			mach_msg_header_t h;
			char body[256];
		} n;
		if (mach_msg(&n.h, MACH_RCV_MSG, 0, sizeof n, notify, MACH_MSG_TIMEOUT_NONE, MACH_PORT_NULL) == MACH_MSG_SUCCESS &&
		    n.h.msgh_id == MACH_NOTIFY_DEAD_NAME)
			_exit(0);
	}
}
