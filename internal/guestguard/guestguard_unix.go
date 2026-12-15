//go:build darwin || linux

package guestguard

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/shibukawa/bacon/internal/hostos"
)

// Supported reports whether Listener can tell containers from other
// clients on this OS; where it cannot, it refuses every connection.
const Supported = true

// A process that runs containers has a file named "<pid>-<start time>" in
// markDir. The start time makes stale files of ended processes harmless,
// so they are only removed on the way. Processes of other users cannot be
// inspected at all, so their connections are refused (ownerPID finds no
// owner); a per-user directory is enough.
var markDir = filepath.Join(os.TempDir(), "bacon-marks")

func markName(pid uint32, start uint64) string {
	return filepath.Join(markDir, fmt.Sprintf("%d-%d", pid, start))
}

func startTime(pid uint32) uint64 { return hostos.ProcessStartTime(pid) }

// MarkProcess records that this process runs containers. It must succeed
// before a guest opens a host connection. The mark lasts until the process exits.
var MarkProcess = sync.OnceValue(func() error {
	pid := uint32(os.Getpid())
	start := startTime(pid)
	if start == 0 {
		return errors.New("mark container process: cannot read own start time")
	}
	if err := os.MkdirAll(markDir, 0o700); err != nil {
		return fmt.Errorf("mark container process: %w", err)
	}
	if err := os.WriteFile(markName(pid, start), nil, 0o600); err != nil {
		return fmt.Errorf("mark container process: %w", err)
	}
	removeStaleMarks()
	return nil
})

func removeStaleMarks() {
	ents, _ := os.ReadDir(markDir)
	for _, e := range ents {
		p, s, ok := strings.Cut(e.Name(), "-")
		pid, err1 := strconv.ParseUint(p, 10, 32)
		start, err2 := strconv.ParseUint(s, 10, 64)
		if ok && err1 == nil && err2 == nil && startTime(uint32(pid)) != start {
			os.Remove(filepath.Join(markDir, e.Name()))
		}
	}
}

// process names a process by ID and start time, which together cannot be
// reused.
type process struct {
	pid   uint32
	start uint64
}

func openProcess(pid uint32) (*process, error) {
	start := startTime(pid)
	if start == 0 {
		return nil, errors.New("no such process")
	}
	return &process{pid, start}, nil
}

func (p *process) close() {}

func (p *process) runsContainers() bool {
	_, err := os.Stat(markName(p.pid, p.start))
	return !errors.Is(err, os.ErrNotExist)
}

// ended reports whether the process is gone (or another took its ID).
func (p *process) ended() bool { return startTime(p.pid) != p.start }
