package vm

func (m *PhysMem) RemapRAM() bool { return m.remapRAM() }

var RemapSelfTest = remapSelfTest

func Shareable(addr uintptr, size uint64) error { _, err := shareable(addr, size); return err }

var Alias = alias
