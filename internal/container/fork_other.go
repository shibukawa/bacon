//go:build !linux && !darwin

package container

import (
	"os"
	"path/filepath"

	"github.com/shibukawa/bacon/internal/image"
)

// CheckpointPath is where Checkpoint puts the checkpoint for container id:
// in memory where the system has a place for it (memCheckpointDir), else in
// the container's directory.
func CheckpointPath(store *image.Store, id string) string {
	if dir := memCheckpointDir(); dir != "" {
		return filepath.Join(dir, id+".checkpoint")
	}
	return filepath.Join(store.Root, "containers", id, "checkpoint")
}

// forkPaths returns where a copy, newID, is written: in place.
func forkPaths(store *image.Store, src, newID string) (dir, checkpoint string) {
	return filepath.Join(store.Root, "containers", newID), CheckpointPath(store, newID)
}

// TakeFork has nothing to move: the copy was written in place.
func TakeFork(store *image.Store, src, newID string) error { return nil }

// ForgetFork removes what is left of a copy that did not start.
func ForgetFork(store *image.Store, src, newID string) {
	os.Remove(CheckpointPath(store, newID))
	os.RemoveAll(filepath.Join(store.Root, "containers", newID))
}

// OwnDirs returns the directories that container id's process may write.
func OwnDirs(store *image.Store, id string) []string {
	return []string{filepath.Join(store.Root, "containers", id)}
}

// RemoveDirs deletes container id's directory.
func RemoveDirs(root, id string) error {
	return os.RemoveAll(filepath.Join(root, "containers", id))
}
