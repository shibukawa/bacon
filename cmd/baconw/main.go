//go:build windows

// Command baconw runs bacon.exe beside it without a console window, as
// pythonw does python: it is a program for windows (-H windowsgui), so that
// Windows gives it no console, and it starts bacon with none either. The Run
// key of "bacon service" starts "baconw.exe service start" at login, which
// would otherwise open a console, or Windows Terminal, for a moment.
//
// Leading NAME=VALUE arguments set environment variables for bacon, as env
// does (BACON_HOME=D:\bacon service start). It ends with bacon's exit code.
// What bacon writes goes nowhere: bacon serve writes serve.log.
package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

func main() {
	self, err := os.Executable()
	if err != nil {
		os.Exit(125)
	}
	args := os.Args[1:]
	env := os.Environ()
	for len(args) > 0 && strings.Contains(args[0], "=") && !strings.HasPrefix(args[0], "-") {
		env = append(env, args[0])
		args = args[1:]
	}
	cmd := exec.Command(filepath.Join(filepath.Dir(self), "bacon.exe"), args...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		os.Exit(127)
	}
	os.Exit(cmd.ProcessState.ExitCode())
}
