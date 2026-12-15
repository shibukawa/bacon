package main

import (
	"os"
	"path/filepath"

	"github.com/shibukawa/bacon/internal/container"
)

// addGPU exposes /dev/dxg and mounts the Linux GPU libraries that come with
// the Windows drivers at the paths WSL2 uses, where they expect each other.
func addGPU(spec *container.Spec) {
	spec.GPU = true
	const lib = "/usr/lib/wsl/lib"
	sys := filepath.Join(os.Getenv("SystemRoot"), "System32")
	// Two Windows directories make up WSL2's library directory: drivers fill
	// the first, WSL itself provides libdxcore. The path is fixed, Intel's
	// runtime opens libdxcore there by its full name.
	for _, dir := range []string{filepath.Join(sys, `lxss\lib`), filepath.Join(os.Getenv("ProgramFiles"), `WSL\lib`)} {
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if !e.IsDir() {
				spec.Binds = append(spec.Binds, container.Bind{Host: filepath.Join(dir, e.Name()), Guest: lib + "/" + e.Name(), ReadOnly: true})
			}
		}
	}
	spec.Binds = append(spec.Binds, container.Bind{Host: filepath.Join(sys, `DriverStore\FileRepository`), Guest: "/usr/lib/wsl/drivers", ReadOnly: true})
	spec.Env = append([]string{"LD_LIBRARY_PATH=" + lib}, spec.Env...)
}
