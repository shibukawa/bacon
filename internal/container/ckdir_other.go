//go:build !linux

package container

// memCheckpointDir returns a directory in memory for checkpoints, or "" to
// keep them with the container (see ckdir_linux.go).
func memCheckpointDir() string { return "" }
