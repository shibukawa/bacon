package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
)

// execProgram runs path in this console and returns its exit code. Ctrl+C
// reaches it from the console; this process only waits.
func execProgram(path string, args, env []string) int { return execAs(path, path, args, env) }

// execAs is execProgram with argv0 as the name the program gets, which is the
// first word of its command line.
func execAs(path, argv0 string, args, env []string) int {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt)
	defer signal.Stop(sigs)
	cmd := exec.Command(path, args...)
	cmd.Args[0] = argv0
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 1
	}
	return cmd.ProcessState.ExitCode()
}
