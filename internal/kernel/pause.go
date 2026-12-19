package kernel

import "errors"

// Pause stops all threads of the container until Unpause (docker pause).
// Starting processes and checkpoints wait until then, so callers should
// refuse both meanwhile. Signals stay pending, but Kill and SIGKILL end the
// container at once.
func (k *Kernel) Pause() error {
	if !k.Running() {
		return errors.New("the container is not running")
	}
	if k.paused.Load() {
		return errors.New("the container is paused already")
	}
	if err := k.freeze(); err != nil {
		return err
	}
	k.paused.Store(true)
	if k.killed.Load() { // meanwhile
		k.Unpause()
	}
	return nil
}

// Unpause lets a paused container continue.
func (k *Kernel) Unpause() {
	if k.paused.CompareAndSwap(true, false) {
		k.thaw()
	}
}

// endPause lets the threads of a container run that are to end.
func (k *Kernel) endPause() {
	k.killed.Store(true)
	k.Unpause()
}

// SetLimits replaces the limits of the running container (docker update). How
// much memory there is does not change.
func (k *Kernel) SetLimits(l Limits) {
	k.mu.Lock()
	k.Limits = l
	k.mu.Unlock()
	k.limitCPUs()
}
