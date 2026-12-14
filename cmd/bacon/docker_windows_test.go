package main

import (
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/windows/registry"
)

func TestMain(m *testing.M) {
	code := m.Run()
	registry.DeleteKey(registry.CURRENT_USER, fmt.Sprintf(`Software\bacon-test-feature-%d`, os.Getpid()))
	os.Exit(code)
}
