package kernel

import "github.com/shibukawa/bacon/internal/cfunc"

// A dispatch semaphore, for a thread locked to its OS thread to sleep on
// (see osSelect).
var (
	semCreate  = cfunc.New("", "dispatch_semaphore_create")
	semWait    = cfunc.New("", "dispatch_semaphore_wait")
	semSignal  = cfunc.New("", "dispatch_semaphore_signal")
	semRelease = cfunc.New("", "dispatch_release")
)

const haveOSSem = true

type osSem uintptr

func newOSSem() osSem    { r, _ := semCreate.Call(0); return osSem(r) }
func (s osSem) wait()    { semWait.Call(uintptr(s), ^uintptr(0)) } // DISPATCH_TIME_FOREVER
func (s osSem) signal()  { semSignal.Call(uintptr(s)) }
func (s osSem) release() { semRelease.Call(uintptr(s)) }
