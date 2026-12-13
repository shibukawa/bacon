//go:build windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/shibukawa/tct/internal/procname"
)

// runNamed runs this command line again in a process named after the image
// and returns its exit code, or false if it could not be started. The process
// shares our console and gets Ctrl+C from there.
func runNamed(root, name string) (int, bool) {
	exe, err := procname.Exe(root, name)
	if err != nil {
		return 0, false
	}
	if self, err := os.Executable(); err != nil || exe == self {
		return 0, false
	}
	job, err := killOnExitJob()
	if err != nil {
		return 0, false
	}
	defer windows.CloseHandle(job)
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt) // leave it to the container
	defer signal.Stop(sigs)
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return 0, false
	}
	var jerr error
	err = cmd.Process.WithHandle(func(h uintptr) {
		jerr = windows.AssignProcessToJobObject(job, windows.Handle(h))
	})
	if errors.Join(err, jerr) != nil {
		cmd.Process.Kill()
		cmd.Wait()
		return 0, false
	}
	cmd.Wait()
	return cmd.ProcessState.ExitCode(), true
}

// killOnExitJob returns a job whose processes end when this process does.
func killOnExitJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	if err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}
