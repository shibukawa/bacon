package vfs

import (
	"io"
	"os"
)

// emptyDir reports whether dir has no files.
func emptyDir(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = f.Readdirnames(1)
	return err == io.EOF
}
