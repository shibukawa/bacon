//go:build !(linux && (amd64 || arm64))

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "bacon-gpu: only Linux needs this program")
	os.Exit(1)
}
