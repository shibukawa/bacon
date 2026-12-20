package vm

import "github.com/shibukawa/bacon/internal/whp"

// UsesHypervisor reports whether NewMachine makes a VM of WHP, for which a
// confined process needs a token (lockdown.HypervisorToken).
func UsesHypervisor() bool { return usesWHP() && whp.Present() }

// UseToken makes NewMachine use the token with handle h; 0 means none.
func UseToken(h uint64) { whp.UseToken(h) }

// DropToken closes it. Guest code must not run before.
func DropToken() { whp.DropToken() }
