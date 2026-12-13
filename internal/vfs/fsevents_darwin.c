#include <CoreServices/CoreServices.h>
#include <dispatch/dispatch.h>
#include <fcntl.h>
#include <sys/param.h>
#include <unistd.h>
#include "_cgo_export.h"

// The FSEvents callback for the streams of hostwatch_darwin.go: it hands the
// paths to Go, then says the batch is complete.
static void tct_fsevents_cb(ConstFSEventStreamRef st, void *info, size_t n, void *paths,
                            const FSEventStreamEventFlags flags[], const FSEventStreamEventId ids[]) {
	char **p = (char **)paths;
	for (size_t i = 0; i < n; i++) {
		tctHostEvent((uintptr_t)info, p[i], (unsigned)flags[i]);
	}
	tctHostEventsDone((uintptr_t)info);
}

FSEventStreamRef tct_watch_start(const char *path, uintptr_t ctx, double latency, void **queue) {
	CFStringRef s = CFStringCreateWithCString(NULL, path, kCFStringEncodingUTF8);
	if (!s) return NULL;
	CFArrayRef a = CFArrayCreate(NULL, (const void **)&s, 1, &kCFTypeArrayCallBacks);
	FSEventStreamContext c = {0, (void *)ctx, NULL, NULL, NULL};
	FSEventStreamRef st = FSEventStreamCreate(NULL, tct_fsevents_cb, &c, a, kFSEventStreamEventIdSinceNow, latency,
		kFSEventStreamCreateFlagFileEvents | kFSEventStreamCreateFlagNoDefer | kFSEventStreamCreateFlagWatchRoot);
	CFRelease(a);
	CFRelease(s);
	if (!st) return NULL;
	dispatch_queue_t q = dispatch_queue_create("tct.hostwatch", DISPATCH_QUEUE_SERIAL);
	FSEventStreamSetDispatchQueue(st, q);
	if (!FSEventStreamStart(st)) {
		FSEventStreamInvalidate(st);
		FSEventStreamRelease(st);
		dispatch_release(q);
		return NULL;
	}
	*queue = q;
	return st;
}

static void tct_noop(void *p) {}

// tct_watch_stop ends the stream; no callback runs after it returns.
void tct_watch_stop(FSEventStreamRef st, void *queue) {
	dispatch_queue_t q = queue;
	FSEventStreamStop(st);
	FSEventStreamInvalidate(st);
	FSEventStreamRelease(st);
	dispatch_sync_f(q, NULL, tct_noop); // wait for a callback in progress
	dispatch_release(q);
}

// tct_getpath writes the path of the open directory as the file system
// stores it (symbolic links resolved, the case of the names on disk).
int tct_getpath(const char *path, char *out) {
	int fd = open(path, O_RDONLY | O_DIRECTORY);
	if (fd < 0) return -1;
	int r = fcntl(fd, F_GETPATH, out);
	close(fd);
	return r;
}
