package kernel

import (
	"reflect"
	"testing"

	"github.com/shibukawa/bacon/internal/vfs"
)

// TestRecordUnion: what the host holds of a container's record locks is
// per byte the strongest, flock apart.
func TestRecordUnion(t *testing.T) {
	a, b := new(FDTable), new(FDTable)
	locks := []fileLock{
		{kind: lkPOSIX, owner: a, start: 0, end: 10},
		{kind: lkPOSIX, owner: b, start: 5, end: 20},
		{kind: lkOFD, owner: b, write: true, start: 8, end: 12},
		{kind: lkPOSIX, owner: a, start: 30, end: lockEOF},
		{kind: lkFlock, owner: a, write: true, start: 0, end: lockEOF},
	}
	want := []hostSeg{{0, 8, vfs.LockRead}, {8, 12, vfs.LockWrite}, {12, 20, vfs.LockRead}, {30, lockEOF, vfs.LockRead}}
	if got := recordUnion(locks); !reflect.DeepEqual(got, want) {
		t.Errorf("recordUnion: %v, want %v", got, want)
	}
	if got := flockUnion(locks); got != vfs.LockWrite {
		t.Errorf("flockUnion: %v", got)
	}
}
