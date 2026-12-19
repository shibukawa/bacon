//go:build !linux && !darwin

package container

import (
	"strings"
	"testing"
)

// TestConfineRequired: with nothing to confine with, BACON_LOCKDOWN=require
// stops the start rather than letting it run unconfined.
func TestConfineRequired(t *testing.T) {
	t.Setenv("BACON_LOCKDOWN", "require")
	if err := Confine(nil, "c", nil, nil); err == nil || !strings.Contains(err.Error(), "cannot confine") {
		t.Fatalf("Confine: %v, want an error", err)
	}
	t.Setenv("BACON_LOCKDOWN", "")
	if err := Confine(nil, "c", nil, nil); err != nil {
		t.Fatalf("Confine without require: %v", err)
	}
}
