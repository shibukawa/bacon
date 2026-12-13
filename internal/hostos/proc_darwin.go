package hostos

import "golang.org/x/sys/unix"

// ProcessStartTime returns when process pid started, in microseconds since
// the epoch, or 0 if there is no such process. Together with the ID it names
// a process for good: IDs are reused, start times with them are not.
func ProcessStartTime(pid uint32) uint64 {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", int(pid))
	if err != nil || kp.Proc.P_pid != int32(pid) {
		return 0
	}
	t := kp.Proc.P_starttime
	return uint64(t.Sec)*1_000_000 + uint64(t.Usec)
}
