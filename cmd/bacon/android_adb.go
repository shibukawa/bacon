package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// androidADBAddr is where the container's adbd is published on the host
// (127.0.0.1:5555), "" if it is not (the label bacon.adb=off, no network,
// not running).
func androidADBAddr(name string) (string, error) {
	var c struct {
		NetworkSettings struct {
			Ports map[string][]struct{ HostIp, HostPort string }
		}
	}
	if err := mustEngine().do("GET", "/containers/"+url.PathEscape(name)+"/json", nil, &c); err != nil {
		return "", err
	}
	for _, b := range c.NetworkSettings.Ports["5555/tcp"] {
		if b.HostPort != "" && b.HostPort != "0" {
			return net.JoinHostPort(b.HostIp, b.HostPort), nil
		}
	}
	return "", nil
}

// adbSerial is the serial by which the SDK's adb knows the device at addr:
// emulator-5554 for 127.0.0.1:5555 (and the other ports of the emulators,
// which adb's server looks at by itself), else the address, which needs
// adb connect first.
func adbSerial(addr string) (serial string, emulator bool) {
	host, port, err := net.SplitHostPort(addr)
	n, _ := strconv.Atoi(port)
	if err == nil && host == "127.0.0.1" && n >= 5555 && n <= 5585 && n%2 == 1 {
		return "emulator-" + strconv.Itoa(n-1), true
	}
	return addr, false
}

// printADB says how the SDK's adb reaches the container.
func printADB(name string) {
	addr, err := androidADBAddr(name)
	if err != nil || addr == "" {
		return
	}
	serial, _ := adbSerial(addr)
	if serial == addr {
		fmt.Fprintf(os.Stderr, "  adb: %s (adb connect %s)\n", addr, addr)
		return
	}
	fmt.Fprintf(os.Stderr, "  adb: %s (%s)\n", serial, addr)
}

// findADB is the SDK's adb: $ANDROID_HOME's (or $ANDROID_SDK_ROOT's), the
// one on PATH, or the one of Android Studio's SDK.
func findADB() (string, error) {
	exe := "adb"
	if runtime.GOOS == "windows" {
		exe = "adb.exe"
	}
	for _, env := range []string{"ANDROID_HOME", "ANDROID_SDK_ROOT"} {
		if d := os.Getenv(env); d != "" {
			if p := filepath.Join(d, "platform-tools", exe); isFile(p) {
				return p, nil
			}
		}
	}
	if p, err := exec.LookPath(exe); err == nil {
		return p, nil
	}
	home, _ := os.UserHomeDir()
	var studio string
	switch runtime.GOOS {
	case "darwin":
		studio = filepath.Join(home, "Library", "Android", "sdk")
	case "windows":
		studio = filepath.Join(os.Getenv("LOCALAPPDATA"), "Android", "Sdk")
	default:
		studio = filepath.Join(home, "Android", "Sdk")
	}
	if p := filepath.Join(studio, "platform-tools", exe); isFile(p) {
		return p, nil
	}
	return "", errors.New("no adb: install the Android SDK's platform-tools, or set ANDROID_HOME")
}

// adbSees reports whether adb's server lists the device serial, waiting a
// little for a server that it starts to look for emulators.
func adbSees(adb, serial string) bool {
	for i := range 6 {
		if i > 0 {
			time.Sleep(500 * time.Millisecond)
		}
		out, err := exec.Command(adb, "devices").Output()
		if err != nil {
			return false
		}
		for _, line := range strings.Split(string(out), "\n") {
			if f := strings.Fields(line); len(f) >= 2 && f[0] == serial && f[1] == "device" {
				return true
			}
		}
	}
	return false
}

// androidADB is bacon android adb: the SDK's adb, on the container's adbd.
func androidADB(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintf(os.Stderr, "Usage:  %s android adb CONTAINER [ADB ARGS...]\n\nRuns the Android SDK's adb on the container's adbd (adb -s SERIAL ARGS...).\n", prog())
		return 2
	}
	name, rest := args[0], args[1:]
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}
	// adbd sleeps with the rest of a container whose window was closed.
	if _, err := androidWake(name); err != nil {
		return fail(err)
	}
	addr, err := androidADBAddr(name)
	if err != nil {
		return fail(err)
	}
	if addr == "" {
		fmt.Fprintf(os.Stderr, "%s: %s publishes no adbd (it is not running, has no network, or has the label bacon.adb=off)\n", prog(), name)
		return 1
	}
	adb, err := findADB()
	if err != nil {
		return fail(err)
	}
	serial, emulator := adbSerial(addr)
	if !emulator || !adbSees(adb, serial) {
		// adb's server finds only the emulators' ports by itself, and a
		// server that just started has not looked yet.
		serial = addr
		if err := exec.Command(adb, "connect", addr).Run(); err != nil {
			return fail(fmt.Errorf("adb connect %s: %w", addr, err))
		}
	}
	if len(rest) == 0 {
		rest = []string{"shell"}
	}
	cmd := exec.Command(adb, append([]string{"-s", serial}, rest...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
			return ee.ExitCode()
		}
		return fail(err)
	}
	return 0
}
