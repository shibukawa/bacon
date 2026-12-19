package container

import (
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/vm"
)

// TestVDSO runs testdata/vdso: the guest's clocks come from the vDSO, by
// the TSC, agree with the system calls and with the host's wall clock.
func TestVDSO(t *testing.T) {
	if !vm.TSCStable() {
		t.Skip("the host's TSC does not keep time: the vDSO makes system calls")
	}
	out := runGuestGoWith(t, "vdso", nil)
	host := time.Now().UnixNano()
	if runtime.GOOS == "windows" && strings.HasPrefix(out, "system calls: ") {
		t.Skip("the guest's TSC cannot be measured on this host, as where it is a VM: ", out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || lines[2] != "ok" {
		t.Fatalf("output %q", out)
	}
	guest, err := strconv.ParseInt(strings.TrimPrefix(lines[0], "realtime "), 10, 64)
	if err != nil {
		t.Fatalf("output %q", out)
	}
	if d := time.Duration(host - guest); d < 0 || d > 2*time.Second {
		t.Errorf("guest realtime %v behind the host's", d)
	}
	t.Log(lines[1])
}
