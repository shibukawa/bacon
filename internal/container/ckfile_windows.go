package container

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// On Windows the copy does not open the checkpoint file again: antivirus
// software scans a file that was written when it is next opened, and with
// guest memory in it that takes long (about 0.4s for PostgreSQL). The source
// keeps a handle open instead (keepCheckpoint), the server moves it to the
// copy's process, and the copy reads through it and deletes the file with it.

// createCheckpoint creates the file for a checkpoint. It may be deleted
// through a handle while it is open.
func createCheckpoint(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.DELETE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.CREATE_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

// keepCheckpoint returns a second handle of f, which stays open when f is
// closed, or 0.
func keepCheckpoint(f *os.File) uintptr {
	var h windows.Handle
	cur := windows.CurrentProcess()
	if windows.DuplicateHandle(cur, windows.Handle(f.Fd()), cur, &h, 0, false, windows.DUPLICATE_SAME_ACCESS) != nil {
		return 0
	}
	return uintptr(h)
}

// CloseCheckpoint closes a handle from Checkpoint that was not handed on.
func CloseCheckpoint(h uintptr) {
	if h != 0 {
		windows.CloseHandle(windows.Handle(h))
	}
}

// removeCheckpoint closes and deletes the checkpoint file f. Deleting it by
// name would open it again.
func removeCheckpoint(f *os.File, path string) {
	h := windows.Handle(f.Fd())
	ex := uint32(windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_POSIX_SEMANTICS)
	done := windows.SetFileInformationByHandle(h, windows.FileDispositionInfoEx, (*byte)(unsafe.Pointer(&ex)), 4) == nil
	if !done {
		del := uint32(1) // FILE_DISPOSITION_INFO.DeleteFile
		done = windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, (*byte)(unsafe.Pointer(&del)), 4) == nil
	}
	f.Close()
	if !done {
		os.Remove(path)
	}
}
