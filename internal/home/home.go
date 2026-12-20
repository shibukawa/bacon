// Package home says where bacon keeps its store.
package home

import (
	"os"
	"path/filepath"
	"runtime"
)

// Where the store is. BACON_HOME puts all of it in one directory. Without
// it, bacon uses the directories that each system has for the data and the
// caches of programs, not a directory of its own in the home directory:
//
//   - Data (volumes, containers, settings, layers that only this machine
//     has): ~/Library/Application Support/bacon on macOS,
//     $XDG_DATA_HOME/bacon (~/.local/share/bacon) on Linux, as Docker
//     without root and Podman do, and %LOCALAPPDATA%\bacon on Windows (not
//     Roaming: that is copied over the network at each sign-in).
//   - Layers that were pulled, which can be pulled again: os.UserCacheDir
//     (~/Library/Caches/bacon, ~/.cache/bacon). On Windows that is
//     %LOCALAPPDATA% too, so they stay with the data.
//
// A store made in ~/.bacon by older versions is used as it was, all in one.

// Root is the directory of the store's data.
func Root() string {
	if v := os.Getenv("BACON_HOME"); v != "" {
		return v
	}
	if old := legacyRoot(); old != "" {
		return old
	}
	if d := dataBase(); d != "" {
		return filepath.Join(d, "bacon")
	}
	return homeRoot()
}

// Cache is where the store at root keeps the layers that were pulled: in
// root itself, unless that is the default of this system.
func Cache(root string) string {
	if os.Getenv("BACON_HOME") != "" || legacyRoot() != "" || dataBase() == "" || root != Root() {
		return root
	}
	c, err := os.UserCacheDir()
	if err != nil || !filepath.IsAbs(c) {
		return root
	}
	return filepath.Join(c, "bacon")
}

// SocketDir is where the store at root has the socket of its Engine API. On
// macOS that is not root, whose path has a space ("Application Support"):
// DOCKER_HOST would need quotes in a shell, and Java's URI, which
// Testcontainers parses it with, does not take it. A socket is made again by
// each bacon serve, so the cache will do.
func SocketDir(root string) string {
	if runtime.GOOS == "darwin" {
		return Cache(root)
	}
	return root
}

// homeRoot is the store of older versions.
func homeRoot() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".bacon")
}

// legacyRoot is the store of older versions, if there is one.
func legacyRoot() string {
	p := homeRoot()
	if fi, err := os.Stat(p); err == nil && fi.IsDir() {
		return p
	}
	return ""
}

// dataBase is the directory of programs' data, "" if unknown.
func dataBase() string {
	var d string
	switch runtime.GOOS {
	case "windows":
		d = os.Getenv("LOCALAPPDATA")
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil {
			d = filepath.Join(home, "Library", "Application Support")
		}
	default:
		if d = os.Getenv("XDG_DATA_HOME"); !filepath.IsAbs(d) { // the XDG rule for relative paths
			d = ""
			if home, err := os.UserHomeDir(); err == nil {
				d = filepath.Join(home, ".local", "share")
			}
		}
	}
	if !filepath.IsAbs(d) {
		return ""
	}
	return d
}
