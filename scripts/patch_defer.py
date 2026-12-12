import re

p = 'internal/mm/mm.go'
s = open(p, encoding='utf-8').read()
s = s.replace("as.phys.FreePage(arm64.OA(d))", "as.deferFree(arm64.OA(d))")
s = s.replace("as.phys.FreePage(old)", "as.deferFree(old)")
s = s.replace("""func (as *AddressSpace) Release() {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.unmapLocked(0, UserTop)
	as.tables.Free()
}""", """func (as *AddressSpace) Release() {
	as.mu.Lock()
	as.unmapLocked(0, UserTop)
	as.tables.Free()
	as.mu.Unlock()
	as.ReleasePending()
}

// deferFree queues a page whose mapping was removed. It must not be reused
// until every vCPU running this address space has invalidated its TLB, so
// the kernel calls ReleasePending after the shootdown. Called with as.mu held.
func (as *AddressSpace) deferFree(pa uint64) {
	as.pending = append(as.pending, pa)
}

// ReleasePending frees pages queued by deferFree.
func (as *AddressSpace) ReleasePending() {
	as.mu.Lock()
	p := as.pending
	as.pending = nil
	as.mu.Unlock()
	for _, pa := range p {
		as.phys.FreePage(pa)
	}
}""")
s = s.replace("\tTLBGen atomic.Uint64\n", "\tTLBGen atomic.Uint64\n\tpending []uint64 // pages awaiting TLB shootdown\n", 1)
open(p, 'w', encoding='utf-8').write(s)

p = 'internal/kernel/kernel.go'
s = open(p, encoding='utf-8').read()
old = """		gen := as.TLBGen.Load()
		if gen != v.FlushGen {
			flush = true
			v.FlushGen = gen
		}
		t.inGuest.Store(true)
		if t.kill.Load() || t.signalPending() {"""
new = """		// Publish inGuest before sampling the TLB generation: a thread that
		// changes mappings bumps the generation and then checks inGuest, so
		// either it sees us (and kicks us) or we see its new generation.
		t.inGuest.Store(true)
		gen := as.TLBGen.Load()
		if gen != v.FlushGen {
			flush = true
			v.FlushGen = gen
		}
		if t.kill.Load() || t.signalPending() {"""
assert old in s
s = s.replace(old, new)
old = """		if as.TLBGen.Load() != gen {
			t.P.kickOthers(t, as)
		}"""
new = """		if as.TLBGen.Load() != gen {
			t.P.kickOthers(t, as)
		}
		as.ReleasePending()"""
assert old in s
s = s.replace(old, new)
old = """	for _, t := range ts {
		if t.vcpu != nil {
			t.vcpu.Cancel()
		}
	}
}"""
new = """	// Wait until each one has really left the guest; cancel is retried
	// because a cancel issued just before WHvRunVirtualProcessor may be lost.
	for _, t := range ts {
		for i := 0; t.inGuest.Load(); i++ {
			if t.vcpu != nil {
				t.vcpu.Cancel()
			}
			if i > 0 {
				time.Sleep(20 * time.Microsecond)
			}
		}
	}
}"""
assert old in s
s = s.replace(old, new)
open(p, 'w', encoding='utf-8').write(s)
print("ok")
