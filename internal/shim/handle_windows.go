package shim

import "golang.org/x/sys/windows"

// takeHandle moves handle h of process pid into this process.
func takeHandle(pid int, h uint64) (uintptr, error) {
	p, err := windows.OpenProcess(windows.PROCESS_DUP_HANDLE, false, uint32(pid))
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(p)
	var mine windows.Handle
	err = windows.DuplicateHandle(p, windows.Handle(h), windows.CurrentProcess(), &mine, 0, false,
		windows.DUPLICATE_SAME_ACCESS|windows.DUPLICATE_CLOSE_SOURCE)
	return uintptr(mine), err
}

// giveHandle duplicates h into process pid and returns its value there.
func giveHandle(pid int, h uintptr) (uint64, error) {
	p, err := windows.OpenProcess(windows.PROCESS_DUP_HANDLE, false, uint32(pid))
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(p)
	var theirs windows.Handle
	err = windows.DuplicateHandle(windows.CurrentProcess(), windows.Handle(h), p, &theirs, 0, false, windows.DUPLICATE_SAME_ACCESS)
	return uint64(theirs), err
}

func closeHandle(h uintptr) { windows.CloseHandle(windows.Handle(h)) }
