//go:build unix

package main

import "golang.org/x/sys/unix"

// diskFree says how much room there is where bacon keeps images.
func diskFree(root string) kv {
	var fs unix.Statfs_t
	if err := unix.Statfs(existingParent(root), &fs); err != nil {
		return kv{"Disk free", err.Error()}
	}
	return kv{"Disk free", gib(fs.Bavail*uint64(fs.Bsize)) + " at " + root}
}
