//go:build !windows && !darwin

package main

import (
	"fmt"
	"os"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/monitor"
)

func cmdNames([]string) int {
	fmt.Fprintln(os.Stderr, "bacon: names for containers are only available on Windows and macOS so far")
	return 1
}

func namesFeatures(*api.Daemon) []monitor.Feature { return nil }
