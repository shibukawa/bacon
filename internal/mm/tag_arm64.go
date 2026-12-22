package mm

// Untag drops the tag of a user address: on arm64 its top byte, which the
// MMU ignores for EL0 (TCR_EL1.TBI0, as Linux sets it). Bionic's allocator
// tags the pointers it returns, and they come back in system calls. Linux
// takes them once a program asks (PR_SET_TAGGED_ADDR_CTRL); bacon always
// does. Kernel addresses (bit 55 set) stay as they are.
func Untag(va uint64) uint64 {
	if va&(1<<55) == 0 {
		return va &^ (0xff << 56)
	}
	return va
}
