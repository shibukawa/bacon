package main

import "syscall"

var breakInsn = []byte{0, 0, 0x20, 0xD4} // brk #0

const breakAdvance = 0

func argument(r *syscall.PtraceRegs) *uint64 { return &r.Regs[0] }
