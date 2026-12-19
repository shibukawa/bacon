package lockdown

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// TestApply confines copies of the test process (it cannot be undone), which
// may start programs or not, and checks what they can do.
func TestApply(t *testing.T) {
	for _, may := range []string{"exec", "none"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestApplyChild$", "-test.v")
		cmd.Env = append(os.Environ(), "LOCKDOWN_TEST="+may)
		out, err := cmd.CombinedOutput()
		t.Logf("%s", out)
		if err != nil {
			t.Fatalf("%s: %v", may, err)
		}
	}
}

func TestApplyChild(t *testing.T) {
	may := os.Getenv("LOCKDOWN_TEST")
	if may == "" {
		t.Skip("run by TestApply")
	}
	st, err := Apply(Policy{Exec: may == "exec"})
	if err != nil {
		t.Fatal(err)
	}
	t.Log(st)
	if !st.Images || st.NoChildren != (may == "none") {
		t.Errorf("status %+v", st)
	}
	err = exec.Command(os.Args[0], "-test.run=^$").Run()
	if (err == nil) != (may == "exec") {
		t.Errorf("starting a program: %v", err)
	}
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		t.Fatal(err)
	}
	defer tok.Close()
	has, err := privileges(tok)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range given {
		var luid windows.LUID
		if windows.LookupPrivilegeValue(nil, windows.StringToUTF16Ptr(name), &luid) == nil && has[luid] {
			t.Errorf("still has %s", name)
		}
	}
	if err := os.WriteFile(filepath.Join(t.TempDir(), "f"), []byte("x"), 0o644); err != nil {
		t.Error(err)
	}
}
