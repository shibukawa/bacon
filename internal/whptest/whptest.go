//go:build windows

// Package whptest is for tests that run containers or virtual processors.
package whptest

import (
	"os"
	"testing"

	"github.com/shibukawa/tct/internal/whp"
)

// Need skips the test unless the hypervisor can be used.
func Need(t testing.TB) {
	t.Helper()
	if !whp.Present() {
		Skip(t, "needs the Windows Hypervisor Platform")
	}
}

// Skip skips the test because this machine lacks something. With
// TCT_TEST_REQUIRE=1 it fails instead: CI sets it where everything is
// provided, so that the tests cannot silently stop running.
func Skip(t testing.TB, args ...any) {
	t.Helper()
	if os.Getenv("TCT_TEST_REQUIRE") == "1" {
		t.Fatal(args...)
	}
	t.Skip(args...)
}
