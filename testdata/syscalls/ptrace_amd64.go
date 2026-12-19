package main

import "syscall"

var breakInsn = []byte{0xCC} // int3

const breakAdvance = 1

func argument(r *syscall.PtraceRegs) *uint64 { return &r.Rax }
