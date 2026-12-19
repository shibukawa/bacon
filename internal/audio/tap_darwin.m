// Recording what the host plays: a Core Audio process tap of every process
// (macOS 14.2), in a private aggregate device that an input queue records
// like a microphone. macOS asks the user once whether the responsible app
// (the terminal, or bacon.app) may record system audio; denied, the tap
// gives silence.

#import <CoreAudio/AudioHardwareTapping.h>
#import <CoreAudio/CATapDescription.h>
#import <Foundation/Foundation.h>
#include <dlfcn.h>

#include "coreaudio_darwin.h"

// The permission has no public API to ask whether it is given. Without one,
// recording blocks until the user answers the prompt (which a stream must
// not), and is silent if denied. TCC's own functions, which other programs
// that tap use, are looked up at run time; missing, the tap is just tried.
static int (*tcc_preflight)(CFStringRef service, CFDictionaryRef options);
static void (*tcc_request)(CFStringRef service, CFDictionaryRef options, void (^done)(Boolean granted));

static void tcc_load(void) {
	static dispatch_once_t once;
	dispatch_once(&once, ^{
		void *h = dlopen("/System/Library/PrivateFrameworks/TCC.framework/Versions/A/TCC", RTLD_NOW | RTLD_LOCAL);
		if (h != NULL) {
			*(void **)&tcc_preflight = dlsym(h, "TCCAccessPreflight");
			*(void **)&tcc_request = dlsym(h, "TCCAccessRequest");
		}
	});
}

int bacon_tap_access(void) {
	tcc_load();
	if (tcc_preflight == NULL) {
		return BACON_TAP_UNKNOWN;
	}
	switch (tcc_preflight(CFSTR("kTCCServiceAudioCapture"), NULL)) {
	case 0:
		return BACON_TAP_ALLOWED;
	case 1:
		return BACON_TAP_DENIED;
	default:
		return BACON_TAP_UNDECIDED;
	}
}

void bacon_tap_request(void) {
	tcc_load();
	if (tcc_request != NULL) {
		tcc_request(CFSTR("kTCCServiceAudioCapture"), NULL, ^(Boolean granted){
		});
	}
}

OSStatus bacon_tap_open(bacon_tap *t) {
	t->tap = t->agg = kAudioObjectUnknown;
	t->uid = NULL;
	if (@available(macOS 14.2, *)) {
		OSStatus st;
		@autoreleasepool {
			// By name: a reference to the class would keep bacon from
			// starting on macOS before 14.2.
			CATapDescription *d = [[NSClassFromString(@"CATapDescription") alloc] initStereoGlobalTapButExcludeProcesses:@[]];
			if (d == nil) {
				return kAudioHardwareUnsupportedOperationError;
			}
			d.name = @"bacon";
			d.privateTap = YES;
			d.muteBehavior = CATapUnmuted;
			st = AudioHardwareCreateProcessTap(d, &t->tap);
			if (st != noErr) {
				[d release];
				t->tap = kAudioObjectUnknown;
				return st;
			}
			NSString *uid = [[NSUUID UUID] UUIDString];
			NSDictionary *desc = @{
				@kAudioAggregateDeviceNameKey : @"bacon: what the host plays",
				@kAudioAggregateDeviceUIDKey : uid,
				@kAudioAggregateDeviceIsPrivateKey : @YES,
				@kAudioAggregateDeviceTapAutoStartKey : @YES,
				@kAudioAggregateDeviceTapListKey : @[ @{
					@kAudioSubTapUIDKey : d.UUID.UUIDString,
					@kAudioSubTapDriftCompensationKey : @YES,
				} ],
			};
			[d release];
			st = AudioHardwareCreateAggregateDevice((__bridge CFDictionaryRef)desc, &t->agg);
			if (st != noErr) {
				t->agg = kAudioObjectUnknown;
				bacon_tap_close(t);
				return st;
			}
			t->uid = CFStringCreateCopy(NULL, (__bridge CFStringRef)uid);
		}
		return noErr;
	}
	return kAudioHardwareUnsupportedOperationError;
}

void bacon_tap_close(bacon_tap *t) {
	if (t->agg != kAudioObjectUnknown) {
		AudioHardwareDestroyAggregateDevice(t->agg);
		t->agg = kAudioObjectUnknown;
	}
	if (@available(macOS 14.2, *)) {
		if (t->tap != kAudioObjectUnknown) {
			AudioHardwareDestroyProcessTap(t->tap);
		}
	}
	t->tap = kAudioObjectUnknown;
	if (t->uid != NULL) {
		CFRelease(t->uid);
		t->uid = NULL;
	}
}
