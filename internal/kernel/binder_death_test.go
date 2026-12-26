package kernel

import "testing"

// A clear of a death notification whose BR_DEAD_BINDER was sent is done
// only after BC_DEAD_BINDER_DONE, as on Linux; one before the death is done
// at once.
func TestBinderClearDeath(t *testing.T) {
	newProc := func() (*binderProc, *binderThread, *binderRef) {
		pr := &binderProc{threads: map[int]*binderThread{}}
		th := &binderThread{proc: pr, wake: make(chan struct{}, 1)}
		return pr, th, &binderRef{death: &binderDeath{cookie: 0x40}}
	}
	clears := func(th *binderThread) int {
		n := 0
		for _, w := range th.todo {
			if w.cmd == brClearDeathDone && w.cookie == 0x40 {
				n++
			}
		}
		return n
	}

	// Not dead yet.
	pr, th, r := newProc()
	pr.clearDeath(th, r, 0x40)
	if clears(th) != 1 || r.death != nil {
		t.Fatalf("clear before the death: %d done", clears(th))
	}

	// Dead, read, cleared, then done.
	pr, th, r = newProc()
	dt := r.death
	dt.sent = true
	w := &binderWork{cmd: brDeadBinder, cookie: 0x40, death: dt}
	pr.deathRead(w)
	pr.clearDeath(th, r, 0x40)
	if clears(th) != 0 {
		t.Fatal("cleared before BC_DEAD_BINDER_DONE")
	}
	pr.deadBinderDone(th, 0x40)
	if clears(th) != 1 || len(pr.delivered) != 0 {
		t.Fatalf("after the done: %d clears, %d delivered", clears(th), len(pr.delivered))
	}

	// Dead but not read yet: the death is read later, and the done answers.
	pr, th, r = newProc()
	dt = r.death
	dt.sent = true
	pr.clearDeath(th, r, 0x40)
	if clears(th) != 0 {
		t.Fatal("cleared before the death was read")
	}
	pr.deathRead(&binderWork{cmd: brDeadBinder, cookie: 0x40, death: dt})
	pr.deadBinderDone(th, 0x40)
	if clears(th) != 1 {
		t.Fatal("no clear after the done")
	}

	// Dead, done, then cleared: at once.
	pr, th, r = newProc()
	dt = r.death
	dt.sent = true
	pr.deathRead(&binderWork{cmd: brDeadBinder, cookie: 0x40, death: dt})
	pr.deadBinderDone(th, 0x40)
	if clears(th) != 0 {
		t.Fatal("a done without a clear answered")
	}
	pr.clearDeath(th, r, 0x40)
	if clears(th) != 1 {
		t.Fatal("clear after the done")
	}
}
