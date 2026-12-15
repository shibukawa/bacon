package container

import (
	"testing"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/whptest"
)

// TestProcExe checks that /proc/PID/exe names the file that runs, as on
// Linux: not the symbolic link it was started through, and the interpreter
// of a script. A program that runs itself again through /proc/self/exe keeps
// its path; once that left a link to itself, which could not be opened.
func TestProcExe(t *testing.T) {
	whptest.Need(t)
	store, err := image.Open(image.DefaultRoot())
	if err != nil {
		whptest.Skip(t, err)
	}
	im, err := store.Lookup("alpine")
	if err != nil {
		whptest.Skip(t, "needs the alpine image:", err)
	}
	var out syncBuf
	c, err := Create(store, testID(), Spec{Image: im, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out, Cmd: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Remove()
	if err := c.Start(); err != nil {
		c.Close()
		t.Fatal(err)
	}
	defer c.Close()

	// In alpine every one of these is busybox.
	const want = "/bin/busybox"
	for _, tc := range []struct{ name, script string }{
		{"link", `readlink /proc/$$/exe`},
		{"applet", `readlink /proc/self/exe`},
		{"relative", `cd /bin && ./sh -c 'readlink /proc/$$/exe'`},
		{"dotdot", `/tmp/../bin/sh -c 'readlink /proc/$$/exe'`},
		{"directory link", `mkdir -p /tmp/d && ln -sf /bin /tmp/d/b && /tmp/d/b/sh -c 'readlink /proc/$$/exe'`},
		{"script", `printf '#!/bin/sh\nreadlink /proc/$$/exe\n' > /tmp/s.sh && chmod +x /tmp/s.sh && /tmp/s.sh`},
		{"maps", `grep -m1 r-xp /proc/$$/maps | awk '{print $NF}'`},
		{"again", `ln -sf /proc/self/exe /tmp/sh && exec /tmp/sh -c 'readlink /proc/$$/exe'`},
		{"again, opened", `ln -sf /proc/self/exe /tmp/sh && exec /tmp/sh -c 'cmp /proc/$$/exe /bin/busybox && echo /bin/busybox'`},
	} {
		if got := run(t, c, "sh", "-c", tc.script); got != want {
			t.Errorf("%s: /proc/PID/exe is %q, want %q", tc.name, got, want)
		}
	}
	// The name of the process stays the one of the script.
	if got := run(t, c, "sh", "-c", `printf '#!/bin/sh\ncat /proc/$$/comm\n' > /tmp/c.sh && chmod +x /tmp/c.sh && /tmp/c.sh`); got != "c.sh" {
		t.Errorf("comm of a script is %q, want %q", got, "c.sh")
	}
}
