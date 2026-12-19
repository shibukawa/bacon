//go:build arm64

package linux

// Message queues and recvmmsg (asm-generic, arm64).
const (
	SYS_MQ_OPEN         = 180
	SYS_MQ_UNLINK       = 181
	SYS_MQ_TIMEDSEND    = 182
	SYS_MQ_TIMEDRECEIVE = 183
	SYS_MQ_NOTIFY       = 184
	SYS_MQ_GETSETATTR   = 185
	SYS_MSGGET          = 186
	SYS_MSGCTL          = 187
	SYS_MSGRCV          = 188
	SYS_MSGSND          = 189
	SYS_RECVMMSG        = 243
)
