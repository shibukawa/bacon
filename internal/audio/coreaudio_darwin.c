// The parts of the Core Audio backend that run on its threads. Sound goes
// through a ring buffer: for playback the Go side writes it and the render
// callback reads it, for recording the queue's callback writes it and the Go
// side reads it. Each position has a single writer, so no lock is needed.

#include "coreaudio_darwin.h"

#include <stdlib.h>
#include <string.h>

static void ring_copy_out(tct_audio *a, float *dst, uint64_t pos, uint32_t n) {
	uint32_t i = pos % a->cap, k = n < a->cap - i ? n : a->cap - i;
	memcpy(dst, a->ring + (size_t)i * a->ch, (size_t)k * a->ch * 4);
	memcpy(dst + (size_t)k * a->ch, a->ring, (size_t)(n - k) * a->ch * 4);
}

static void ring_copy_in(tct_audio *a, const float *src, uint64_t pos, uint32_t n) {
	uint32_t i = pos % a->cap, k = n < a->cap - i ? n : a->cap - i;
	memcpy(a->ring + (size_t)i * a->ch, src, (size_t)k * a->ch * 4);
	memcpy(a->ring, src + (size_t)k * a->ch, (size_t)(n - k) * a->ch * 4);
}

tct_audio *tct_audio_new(uint32_t ch, uint32_t cap) {
	tct_audio *a = calloc(1, sizeof *a);
	a->ch = ch;
	a->cap = cap;
	a->ring = calloc((size_t)cap * ch, 4);
	return a;
}

void tct_audio_free(tct_audio *a) {
	free(a->ring);
	free(a);
}

// Notifications of the HAL, such as a change of the default device, come on
// the main thread's run loop unless told otherwise, and Go does not run one.
void tct_audio_init(void) {
	CFRunLoopRef none = NULL;
	AudioObjectPropertyAddress p = {kAudioHardwarePropertyRunLoop, kAudioObjectPropertyScopeGlobal,
	                                kAudioObjectPropertyElementMain};
	AudioObjectSetPropertyData(kAudioObjectSystemObject, &p, 0, NULL, sizeof none, &none);
}

AudioObjectID tct_default_device(int input) {
	AudioObjectID id = kAudioObjectUnknown;
	UInt32 size = sizeof id;
	AudioObjectPropertyAddress p = {
	    input ? kAudioHardwarePropertyDefaultInputDevice : kAudioHardwarePropertyDefaultOutputDevice,
	    kAudioObjectPropertyScopeGlobal, kAudioObjectPropertyElementMain};
	if (AudioObjectGetPropertyData(kAudioObjectSystemObject, &p, 0, NULL, &size, &id) != noErr) {
		return kAudioObjectUnknown;
	}
	return id;
}

static UInt32 device_u32(AudioObjectID dev, AudioObjectPropertySelector sel, AudioObjectPropertyScope scope) {
	UInt32 v = 0, size = sizeof v;
	AudioObjectPropertyAddress p = {sel, scope, kAudioObjectPropertyElementMain};
	AudioObjectGetPropertyData(dev, &p, 0, NULL, &size, &v);
	return v;
}

// device_latency is the delay of a device to its speaker or from its
// microphone, in seconds.
static double device_latency(AudioObjectID dev, int input) {
	AudioObjectPropertyScope scope = input ? kAudioObjectPropertyScopeInput : kAudioObjectPropertyScopeOutput;
	Float64 rate = 0;
	UInt32 size = sizeof rate;
	AudioObjectPropertyAddress p = {kAudioDevicePropertyNominalSampleRate, kAudioObjectPropertyScopeGlobal,
	                                kAudioObjectPropertyElementMain};
	if (dev == kAudioObjectUnknown || AudioObjectGetPropertyData(dev, &p, 0, NULL, &size, &rate) != noErr || rate <= 0) {
		return 0;
	}
	UInt32 frames = device_u32(dev, kAudioDevicePropertyLatency, scope) +
	                device_u32(dev, kAudioDevicePropertySafetyOffset, scope) +
	                device_u32(dev, kAudioDevicePropertyBufferFrameSize, scope);
	return frames / rate;
}

static AudioStreamBasicDescription float_format(double rate, uint32_t ch) {
	AudioStreamBasicDescription f = {0};
	f.mSampleRate = rate;
	f.mFormatID = kAudioFormatLinearPCM;
	f.mFormatFlags = kAudioFormatFlagIsFloat | kAudioFormatFlagIsPacked;
	f.mBytesPerPacket = f.mBytesPerFrame = 4 * ch;
	f.mFramesPerPacket = 1;
	f.mChannelsPerFrame = ch;
	f.mBitsPerChannel = 32;
	return f;
}

static OSStatus render(void *ref, AudioUnitRenderActionFlags *flags, const AudioTimeStamp *ts, UInt32 bus,
                       UInt32 frames, AudioBufferList *io) {
	tct_audio *a = ref;
	float *out = io->mBuffers[0].mData;
	if (io->mBuffers[0].mDataByteSize < frames * a->ch * 4) {
		frames = io->mBuffers[0].mDataByteSize / (a->ch * 4);
	}
	uint64_t r = atomic_load_explicit(&a->rpos, memory_order_relaxed);
	uint64_t f = atomic_load_explicit(&a->flush, memory_order_acquire);
	if (f > r) {
		r = f;
	}
	uint64_t w = atomic_load_explicit(&a->wpos, memory_order_acquire);
	uint32_t n = w - r < frames ? (uint32_t)(w - r) : frames;
	ring_copy_out(a, out, r, n);
	memset(out + (size_t)n * a->ch, 0, (size_t)(frames - n) * a->ch * 4);
	if (n == 0) {
		*flags |= kAudioUnitRenderAction_OutputIsSilence;
	}
	atomic_store_explicit(&a->rpos, r + n, memory_order_release);
	atomic_fetch_add_explicit(&a->calls, 1, memory_order_relaxed);
	return noErr;
}

OSStatus tct_play_open(tct_audio *a, double rate, uint32_t bitmap, double *latency) {
	AudioComponentDescription d = {kAudioUnitType_Output, kAudioUnitSubType_DefaultOutput,
	                               kAudioUnitManufacturer_Apple, 0, 0};
	AudioComponent c = AudioComponentFindNext(NULL, &d);
	if (c == NULL) {
		return kAudioUnitErr_InvalidElement;
	}
	OSStatus st = AudioComponentInstanceNew(c, &a->unit);
	if (st != noErr) {
		a->unit = NULL;
		return st;
	}
	AudioStreamBasicDescription f = float_format(rate, a->ch);
	st = AudioUnitSetProperty(a->unit, kAudioUnitProperty_StreamFormat, kAudioUnitScope_Input, 0, &f, sizeof f);
	if (st == noErr && bitmap != 0) {
		// The bits are those of WAVEFORMATEXTENSIBLE, and the channels are in
		// their order too.
		AudioChannelLayout l = {0};
		l.mChannelLayoutTag = kAudioChannelLayoutTag_UseChannelBitmap;
		l.mChannelBitmap = bitmap;
		AudioUnitSetProperty(a->unit, kAudioUnitProperty_AudioChannelLayout, kAudioUnitScope_Input, 0, &l, sizeof l);
	}
	AURenderCallbackStruct cb = {render, a};
	if (st == noErr) {
		st = AudioUnitSetProperty(a->unit, kAudioUnitProperty_SetRenderCallback, kAudioUnitScope_Input, 0, &cb,
		                          sizeof cb);
	}
	if (st == noErr) {
		st = AudioUnitInitialize(a->unit);
	}
	if (st != noErr) {
		AudioComponentInstanceDispose(a->unit);
		a->unit = NULL;
		return st;
	}
	Float64 unit = 0;
	UInt32 size = sizeof unit;
	AudioUnitGetProperty(a->unit, kAudioUnitProperty_Latency, kAudioUnitScope_Global, 0, &unit, &size);
	AudioObjectID dev = kAudioObjectUnknown;
	size = sizeof dev;
	AudioUnitGetProperty(a->unit, kAudioOutputUnitProperty_CurrentDevice, kAudioUnitScope_Global, 0, &dev, &size);
	*latency = unit + device_latency(dev, 0);
	return noErr;
}

static void input(void *ref, AudioQueueRef q, AudioQueueBufferRef b, const AudioTimeStamp *ts, UInt32 packets,
                  const AudioStreamPacketDescription *desc) {
	tct_audio *a = ref;
	uint32_t n = b->mAudioDataByteSize / (a->ch * 4);
	uint64_t w = atomic_load_explicit(&a->wpos, memory_order_relaxed);
	uint64_t r = atomic_load_explicit(&a->rpos, memory_order_acquire);
	if (n > a->cap - (w - r)) {
		n = a->cap - (w - r); // the Go side is behind: drop the rest
	}
	ring_copy_in(a, b->mAudioData, w, n);
	atomic_store_explicit(&a->wpos, w + n, memory_order_release);
	atomic_fetch_add_explicit(&a->calls, 1, memory_order_relaxed);
	if (!atomic_load_explicit(&a->closing, memory_order_relaxed)) {
		AudioQueueEnqueueBuffer(q, b, 0, NULL);
	}
}

OSStatus tct_record_open(tct_audio *a, double rate, uint32_t period, double *latency) {
	AudioStreamBasicDescription f = float_format(rate, a->ch);
	OSStatus st = AudioQueueNewInput(&f, input, a, NULL, NULL, 0, &a->queue);
	if (st != noErr) {
		a->queue = NULL;
		return st;
	}
	for (int i = 0; i < TCT_QUEUE_BUFFERS && st == noErr; i++) {
		st = AudioQueueAllocateBuffer(a->queue, period * a->ch * 4, &a->bufs[i]);
		if (st == noErr) {
			st = AudioQueueEnqueueBuffer(a->queue, a->bufs[i], 0, NULL);
		}
	}
	if (st != noErr) {
		AudioQueueDispose(a->queue, true);
		a->queue = NULL;
		return st;
	}
	*latency = device_latency(tct_default_device(1), 1) + period / rate;
	return noErr;
}

OSStatus tct_audio_start(tct_audio *a) {
	return a->unit != NULL ? AudioOutputUnitStart(a->unit) : AudioQueueStart(a->queue, NULL);
}

OSStatus tct_audio_stop(tct_audio *a) {
	return a->unit != NULL ? AudioOutputUnitStop(a->unit) : AudioQueuePause(a->queue);
}

void tct_audio_close(tct_audio *a) {
	if (a->unit != NULL) {
		AudioOutputUnitStop(a->unit);
		AudioUnitUninitialize(a->unit);
		AudioComponentInstanceDispose(a->unit);
		a->unit = NULL;
	}
	if (a->queue != NULL) {
		atomic_store(&a->closing, 1);
		AudioQueueStop(a->queue, true);
		AudioQueueDispose(a->queue, true);
		a->queue = NULL;
	}
}

uint32_t tct_play_fill(tct_audio *a) {
	uint64_t r = atomic_load_explicit(&a->rpos, memory_order_acquire);
	uint64_t f = atomic_load_explicit(&a->flush, memory_order_relaxed);
	return (uint32_t)(atomic_load_explicit(&a->wpos, memory_order_relaxed) - (f > r ? f : r));
}

void tct_play_write(tct_audio *a, const float *src, uint32_t n) {
	uint64_t w = atomic_load_explicit(&a->wpos, memory_order_relaxed);
	ring_copy_in(a, src, w, n);
	atomic_store_explicit(&a->wpos, w + n, memory_order_release);
}

void tct_play_flush(tct_audio *a) {
	atomic_store_explicit(&a->flush, atomic_load_explicit(&a->wpos, memory_order_relaxed), memory_order_release);
}

uint32_t tct_record_read(tct_audio *a, float *dst, uint32_t max) {
	uint64_t r = atomic_load_explicit(&a->rpos, memory_order_relaxed);
	uint64_t w = atomic_load_explicit(&a->wpos, memory_order_acquire);
	uint32_t n = w - r < max ? (uint32_t)(w - r) : max;
	ring_copy_out(a, dst, r, n);
	atomic_store_explicit(&a->rpos, r + n, memory_order_release);
	return n;
}

void tct_record_flush(tct_audio *a) {
	atomic_store_explicit(&a->rpos, atomic_load_explicit(&a->wpos, memory_order_acquire), memory_order_release);
}

uint64_t tct_audio_calls(tct_audio *a) { return atomic_load_explicit(&a->calls, memory_order_relaxed); }
