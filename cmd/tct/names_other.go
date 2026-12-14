//go:build !windows

package main

import (
	"fmt"
	"os"

	"github.com/shibukawa/tct/internal/api"
	"github.com/shibukawa/tct/internal/monitor"
)

func cmdNames([]string) int {
	fmt.Fprintln(os.Stderr, "tct: names for containers are only available on Windows so far")
	return 1
}

func namesFeatures(*api.Daemon) []monitor.Feature { return nil }
