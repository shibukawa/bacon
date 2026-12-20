package whp

import (
	"runtime"
	"sync"

	"golang.org/x/sys/windows"
)

// Windows lets only "Authenticated Users" open the hypervisor's device, which
// the token of a confined container process leaves out (package lockdown).
// Such a process gets a token with them from the server, uses it here alone
// and closes it before guest code runs.

var (
	tokenMu sync.Mutex
	token   windows.Token
)

// UseToken makes the calls that open the hypervisor use the token with handle
// h, until DropToken. 0 means none.
func UseToken(h uint64) {
	tokenMu.Lock()
	token = windows.Token(h)
	tokenMu.Unlock()
}

// DropToken closes the token of UseToken.
func DropToken() {
	tokenMu.Lock()
	defer tokenMu.Unlock()
	if token != 0 {
		token.Close()
		token = 0
	}
}

// privileged calls f with the token of UseToken, if there is one.
func privileged(f func()) {
	tokenMu.Lock()
	defer tokenMu.Unlock()
	if token != 0 {
		runtime.LockOSThread()
		if windows.SetThreadToken(nil, token) == nil {
			defer func() {
				// A thread that kept the token must not run anything else:
				// without UnlockOSThread it ends with its goroutine.
				if windows.RevertToSelf() == nil {
					runtime.UnlockOSThread()
				}
			}()
		} else {
			defer runtime.UnlockOSThread()
		}
	}
	f()
}
