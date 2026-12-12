//go:build windows && amd64

package kernel

// attachFetch lets the vCPU read instruction bytes from the thread's
// address space.
func (t *Thread) attachFetch() {
	t.vcpu.Fetch = func(va uint64, b []byte) error { return t.P.MM.CopyIn(va, b) }
}
