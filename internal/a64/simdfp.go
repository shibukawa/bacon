package a64

// simdFP executes the SIMD and floating-point data processing instructions.
func (c *CPU) simdFP(insn uint32) bool {
	if insn>>28&5 == 1 { // x0x1: scalar floating point
		return c.fpScalar(insn)
	}
	switch insn >> 24 {
	case 0x4E, 0x5E, 0xCE:
		if done, ok := c.crypto(insn); ok {
			return done
		}
	}
	return c.simd(insn)
}
