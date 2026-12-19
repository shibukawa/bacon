#include <AudioToolbox/AudioToolbox.h>
#include <CoreAudio/CoreAudio.h>
#include <stdatomic.h>
#include <stdint.h>

#define BACON_QUEUE_BUFFERS 4

// bacon_audio is one stream: an output unit for playback or an input queue for
// recording, and the ring buffer of cap frames between it and Go.
typedef struct {
	AudioUnit unit;
	AudioQueueRef queue;
	AudioQueueBufferRef bufs[BACON_QUEUE_BUFFERS];
	float *ring;
	uint32_t ch, cap;
	_Atomic uint64_t wpos, rpos;
	_Atomic uint64_t flush; // playback: frames before this are dropped
	_Atomic uint64_t calls; // callbacks so far, to notice a stalled device
	_Atomic int closing;
} bacon_audio;

bacon_audio *bacon_audio_new(uint32_t ch, uint32_t cap);
void bacon_audio_free(bacon_audio *a);
void bacon_audio_init(void);
AudioObjectID bacon_default_device(int input);
OSStatus bacon_play_open(bacon_audio *a, double rate, uint32_t bitmap, double *latency);
// bacon_record_open records the default input device, or the device of uid.
OSStatus bacon_record_open(bacon_audio *a, double rate, uint32_t period, CFStringRef uid, double *latency);
OSStatus bacon_audio_start(bacon_audio *a);
OSStatus bacon_audio_stop(bacon_audio *a);
void bacon_audio_close(bacon_audio *a);
uint32_t bacon_play_fill(bacon_audio *a);
void bacon_play_write(bacon_audio *a, const float *src, uint32_t n);
void bacon_play_flush(bacon_audio *a);
uint32_t bacon_record_read(bacon_audio *a, float *dst, uint32_t max);
void bacon_record_flush(bacon_audio *a);
uint64_t bacon_audio_calls(bacon_audio *a);

// bacon_tap is a tap of what every process plays (macOS 14.2), in a private
// aggregate device whose UID is uid.
typedef struct {
	AudioObjectID tap, agg;
	CFStringRef uid;
} bacon_tap;

OSStatus bacon_tap_open(bacon_tap *t);
void bacon_tap_close(bacon_tap *t);

// bacon_tap_access says whether macOS lets this process (its responsible
// app) record system audio; bacon_tap_request asks the user, without
// waiting for the answer.
enum { BACON_TAP_UNKNOWN = -1, BACON_TAP_ALLOWED, BACON_TAP_DENIED, BACON_TAP_UNDECIDED };
int bacon_tap_access(void);
void bacon_tap_request(void);

// bacon_mic_access returns the AVAuthorizationStatus of the microphone:
// 0 not decided yet, 1 restricted, 2 denied, 3 allowed. bacon_mic_request
// asks the user, without waiting for the answer.
int bacon_mic_access(void);
void bacon_mic_request(void);
