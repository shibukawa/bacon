// Package whptest is for tests that run containers or virtual processors.
package whptest

import (
	"os"
	"testing"
)

// Need skips the test unless the hypervisor can be used.
func Need(t testing.TB) {
	t.Helper()
	if why := missing(); why != "" {
		Skip(t, why)
	}
}

// Skip skips the test because this machine lacks something. With
// BACON_TEST_REQUIRE=1 it fails instead: CI sets it where everything is
// provided, so that the tests cannot silently stop running.
func Skip(t testing.TB, args ...any) {
	t.Helper()
	if os.Getenv("BACON_TEST_REQUIRE") == "1" {
		t.Fatal(args...)
	}
	t.Skip(args...)
}
