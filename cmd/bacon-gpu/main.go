//go:build linux && (amd64 || arm64)

// Command bacon-gpu drives virglrenderer for a container with --gpus on
// Linux (docs/gpu.md). bacon starts it, with a socket as descriptor 3. It is
// a program of its own because it loads the GPU drivers of the distribution.
package main

import (
	"fmt"
	"os"

	"github.com/shibukawa/bacon/internal/virgl/helper"
)

func main() {
	if err := helper.Main(3); err != nil {
		fmt.Fprintln(os.Stderr, "bacon-gpu:", err)
		os.Exit(1)
	}
}
