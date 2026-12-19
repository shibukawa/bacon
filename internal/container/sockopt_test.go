package container

import "testing"

// TestSockopt runs testdata/sockopt: SO_RCVTIMEO and SO_SNDTIMEO end
// blocking calls, SO_LINGER of 0 resets, multicast memberships deliver,
// SOCK_SEQPACKET keeps records and recvmmsg receives several datagrams.
func TestSockopt(t *testing.T) {
	runGuestGo(t, "sockopt")
}

// TestMessageQueues runs testdata/ipcmsg: System V and POSIX message queues.
func TestMessageQueues(t *testing.T) {
	runGuestGo(t, "ipcmsg")
}
