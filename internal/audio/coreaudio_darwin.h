#include <AudioToolbox/AudioToolbox.h>
#include <CoreAudio/CoreAudio.h>
#include <stdatomic.h>
#include <stdint.h>

#define TCT_QUEUE_BUFFERS 4

// tct_audio is one stream: an output unit for playback or an input queue for
// recording, and the ring buffer of cap frames between it and Go.
typedef struct {
	AudioUnit unit;
	AudioQueueRef queue;
	AudioQueueBufferRef bufs[TCT_QUEUE_BUFFERS];
	float *ring;
	uint32_t ch, cap;
	_Atomic uint64_t wpos, rpos;
	_Atomic uint64_t flush; // playback: frames before this are dropped
	_Atomic uint64_t calls; // callbacks so far, to notice a stalled device
	_Atomic int closing;
} tct_audio;

tct_audio *tct_audio_new(uint32_t ch, uint32_t cap);
void tct_audio_free(tct_audio *a);
void tct_audio_init(void);
AudioObjectID tct_default_device(int input);
OSStatus tct_play_open(tct_audio *a, double rate, uint32_t bitmap, double *latency);
OSStatus tct_record_open(tct_audio *a, double rate, uint32_t period, double *latency);
OSStatus tct_audio_start(tct_audio *a);
OSStatus tct_audio_stop(tct_audio *a);
void tct_audio_close(tct_audio *a);
uint32_t tct_play_fill(tct_audio *a);
void tct_play_write(tct_audio *a, const float *src, uint32_t n);
void tct_play_flush(tct_audio *a);
uint32_t tct_record_read(tct_audio *a, float *dst, uint32_t max);
void tct_record_flush(tct_audio *a);
uint64_t tct_audio_calls(tct_audio *a);

// tct_mic_access returns the AVAuthorizationStatus of the microphone:
// 0 not decided yet, 1 restricted, 2 denied, 3 allowed. tct_mic_request
// asks the user, without waiting for the answer.
int tct_mic_access(void);
void tct_mic_request(void);
