package vfs

import "golang.org/x/sys/unix"

func mkfifoAt(dir int, name string) error { return unix.Mkfifoat(dir, name, 0o644) }
