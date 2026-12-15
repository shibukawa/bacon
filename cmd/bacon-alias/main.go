// Command bacon-alias is the docker.exe that "bacon install docker" makes on
// Windows: it runs the bacon named in bacon.target beside it, as docker, and
// ends with its exit code. It is small, so that the name costs little; bacon
// itself would do the same (see package alias).
package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"

	"github.com/shibukawa/bacon/internal/alias"
)

func main() {
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "docker:", err)
		os.Exit(1)
	}
	target, ok := alias.Forward(self)
	if !ok {
		fmt.Fprintln(os.Stderr, "docker: this is the name docker for bacon, but bacon.target is missing beside it; run \"bacon install docker\" again")
		os.Exit(1)
	}
	// Ctrl+C reaches bacon from the console; this only waits.
	signal.Notify(make(chan os.Signal, 1), os.Interrupt)
	cmd := exec.Command(target, os.Args[1:]...)
	cmd.Args[0] = "docker" // the name bacon goes by
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		fmt.Fprintf(os.Stderr, "docker: cannot run bacon (%s): %v; reinstall bacon, or remove the name with \"bacon uninstall docker\"\n", target, err)
		os.Exit(1)
	}
	os.Exit(cmd.ProcessState.ExitCode())
}
