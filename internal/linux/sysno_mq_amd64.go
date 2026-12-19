//go:build amd64

package linux

// POSIX message queues (amd64); the rest is in sysno_amd64.go.
const (
	SYS_MQ_TIMEDSEND    = 242
	SYS_MQ_TIMEDRECEIVE = 243
	SYS_MQ_NOTIFY       = 244
	SYS_MQ_GETSETATTR   = 245
)
