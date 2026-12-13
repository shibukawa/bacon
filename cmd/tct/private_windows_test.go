package main

import (
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// checkPrivate checks that only the user and the system can open path.
func checkPrivate(t *testing.T, path string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if s := sd.String(); !strings.HasPrefix(s, "D:P") || strings.Count(s, "(") != 2 {
		t.Errorf("access to %s: %s", path, s)
	}
}
