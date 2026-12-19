//go:build linux || darwin

package container

import (
	"os"
	"path/filepath"

	"github.com/shibukawa/bacon/internal/image"
)

// On Linux and macOS the process of a container is confined to its own
// directories (package lockdown), so a checkpoint for a copy is written where the
// source may write, and the server moves it into place (TakeFork).

// checkpointDir is the directory of container id's checkpoint, which only
// its process uses.
func checkpointDir(store *image.Store, id string) string {
	if dir := memCheckpointDir(); dir != "" {
		return filepath.Join(dir, id)
	}
	return filepath.Join(store.Root, "containers", id)
}

// CheckpointPath is where the checkpoint for container id is when its
// process starts (Restore): in memory where the system has a place for it
// (memCheckpointDir), else in the container's directory.
func CheckpointPath(store *image.Store, id string) string {
	return filepath.Join(checkpointDir(store, id), "checkpoint")
}

// forkPaths returns where the process of container src writes a copy,
// newID: its directory and its checkpoint, both within src's own.
func forkPaths(store *image.Store, src, newID string) (dir, checkpoint string) {
	dir = filepath.Join(store.Root, "containers", src, "forks", newID)
	if mem := memCheckpointDir(); mem != "" {
		return dir, filepath.Join(mem, src, "forks", newID+".checkpoint")
	}
	return dir, filepath.Join(dir, "checkpoint")
}

// TakeFork moves the copy that container src's process wrote for newID
// into place (container newID's directory and CheckpointPath). The server
// does it: the process may not write there.
func TakeFork(store *image.Store, src, newID string) error {
	dir, ck := forkPaths(store, src, newID)
	if err := os.Rename(dir, filepath.Join(store.Root, "containers", newID)); err != nil {
		return err
	}
	if memCheckpointDir() == "" {
		return nil // it was in the directory
	}
	if err := os.MkdirAll(checkpointDir(store, newID), 0o700); err != nil {
		return err
	}
	return os.Rename(ck, CheckpointPath(store, newID))
}

// ForgetFork removes what is left of a copy that was not taken, and the
// checkpoint directory of a container that is gone.
func ForgetFork(store *image.Store, src, newID string) {
	dir, ck := forkPaths(store, src, newID)
	os.RemoveAll(dir)
	os.Remove(ck)
	if mem := memCheckpointDir(); mem != "" {
		os.RemoveAll(filepath.Join(mem, newID))
	}
}

// OwnDirs returns the directories that container id's process may write
// (besides its bind mounts), creating them.
func OwnDirs(store *image.Store, id string) []string {
	dirs := []string{filepath.Join(store.Root, "containers", id)}
	if mem := memCheckpointDir(); mem != "" {
		dirs = append(dirs, filepath.Join(mem, id))
	}
	for _, d := range dirs {
		os.MkdirAll(d, 0o700)
	}
	return dirs
}

// RemoveDirs deletes container id's directories (OwnDirs), from outside
// its process, which may not remove them itself.
func RemoveDirs(root, id string) error {
	if mem := memCheckpointDir(); mem != "" {
		os.RemoveAll(filepath.Join(mem, id))
	}
	return os.RemoveAll(filepath.Join(root, "containers", id))
}
