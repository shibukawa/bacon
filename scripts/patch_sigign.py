p = 'internal/kernel/signal.go'
s = open(p, encoding='utf-8').read()
old = """	if act.Handler == sigIgn || (act.Handler == sigDfl && defaultIgnored(si.Signo)) {
		return
	}
	p.sharedPending.push(si)
	// Wake a thread that doesn't block it.
	p.mu.Lock()
	var target *Thread
	for _, t := range p.threads {
		if t.sigmask.Load()&sigBit(si.Signo) == 0 {
			target = t
			break
		}
	}
	all := make([]*Thread, 0, len(p.threads))
	for _, t := range p.threads {
		all = append(all, t)
	}
	p.mu.Unlock()
"""
new = """	// Find a thread that doesn't block it.
	p.mu.Lock()
	var target *Thread
	for _, t := range p.threads {
		if t.sigmask.Load()&sigBit(si.Signo) == 0 {
			target = t
			break
		}
	}
	all := make([]*Thread, 0, len(p.threads))
	for _, t := range p.threads {
		all = append(all, t)
	}
	p.mu.Unlock()
	// Ignored signals are discarded only if not blocked: a blocked one stays
	// pending (sigwait/signalfd consumers rely on that).
	ignored := act.Handler == sigIgn || (act.Handler == sigDfl && defaultIgnored(si.Signo))
	if ignored && (target != nil || len(all) == 0) {
		return
	}
	p.sharedPending.push(si)
"""
assert old in s
s = s.replace(old, new)
old = """	if act.Handler == sigIgn || (act.Handler == sigDfl && defaultIgnored(si.Signo)) {
		return
	}
	t.pending.push(si)"""
new = """	ignored := act.Handler == sigIgn || (act.Handler == sigDfl && defaultIgnored(si.Signo))
	if ignored && t.sigmask.Load()&sigBit(si.Signo) == 0 {
		return
	}
	t.pending.push(si)"""
assert old in s
s = s.replace(old, new)
open(p, 'w', encoding='utf-8').write(s)
print("ok")
