// Access to the microphone, which macOS asks the user for. Starting an input
// queue before that is decided blocks until it is.

#import <AVFoundation/AVFoundation.h>

#include "coreaudio_darwin.h"

int bacon_mic_access(void) { return (int)[AVCaptureDevice authorizationStatusForMediaType:AVMediaTypeAudio]; }

void bacon_mic_request(void) {
	[AVCaptureDevice requestAccessForMediaType:AVMediaTypeAudio
	                         completionHandler:^(BOOL granted){
	                         }];
}
