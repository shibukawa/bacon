//go:build !windows && !darwin && !linux

package guestguard

import (
	"errors"
	"net/netip"
)

// Finding the process at the other end of a connection is not implemented
// on this OS yet. Until then every connection is refused: failing open would
// let containers reach the API.

// Supported reports whether Listener can tell containers from other
// clients on this OS; where it cannot, it refuses every connection.
const Supported = false

var errUnsupported = errors.New("the peer process cannot be identified on this OS yet")

// MarkProcess records that this process runs containers.
func MarkProcess() error { return nil }

func ownerPID(local, remote netip.AddrPort) (uint32, error) { return 0, errUnsupported }

type process struct{}

func openProcess(pid uint32) (*process, error) { return nil, errUnsupported }
func (p *process) close()                      {}
func (p *process) runsContainers() bool        { return true }
func (p *process) ended() bool                 { return true }
