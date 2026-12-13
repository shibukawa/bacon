package vm

// A WHP partition has all its VPs from the start (see whp.NewPartition), and
// any thread may run any of them.

// bindVP makes VP idx usable by v's thread.
func (m *Machine) bindVP(v *VCPU, idx uint32) error { return nil }

// unbindVP is called before v's VP goes back to the pool.
func (m *Machine) unbindVP(v *VCPU) {}

// cancelVP makes VP i leave the guest.
func (m *Machine) cancelVP(i uint32) error { return m.Part.Cancel(i) }
