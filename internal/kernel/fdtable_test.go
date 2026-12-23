package kernel

import (
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
)

// TestFDTableLowest checks that Install gives the lowest free descriptor
// however descriptors went (close, close_range, exec), and that a full table
// takes each new descriptor in few steps.
func TestFDTableLowest(t *testing.T) {
	tab := NewFDTable()
	newf := func() *File { return NewFile(&genFile{}, nil, O_RDWR, "") }
	install := func(min int, cloexec bool) int {
		t.Helper()
		fd, err := tab.Install(newf(), min, cloexec, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		return fd
	}
	for i := range 10 {
		if fd := install(0, i%2 == 1); fd != i {
			t.Fatalf("install %d: fd %d", i, fd)
		}
	}
	tab.Close(4)
	if fd := install(0, false); fd != 4 {
		t.Fatalf("after closing 4: fd %d", fd)
	}
	if fd := install(20, false); fd != 20 {
		t.Fatalf("from 20: fd %d", fd)
	}
	if fd := install(0, false); fd != 10 {
		t.Fatalf("after 20: fd %d", fd)
	}
	tab.CloseRange(2, 3, false)
	if fd := install(0, false); fd != 2 {
		t.Fatalf("after close_range 2-3: fd %d", fd)
	}
	tab.Exec() // closes 1, 3 (gone), 5, 7, 9
	if fd := install(0, false); fd != 1 {
		t.Fatalf("after exec: fd %d", fd)
	}
	tab.InstallAt(3, newf(), false)
	if fd := install(0, false); fd != 5 {
		t.Fatalf("after dup2 to 3: fd %d", fd)
	}
	if _, err := tab.Install(newf(), 0, false, 6); err != EMFILE {
		t.Fatalf("full table below 6: %v", err)
	}

	// A hundred thousand descriptors: quadratic would be 5e9 steps.
	big := NewFDTable()
	for i := range 100000 {
		if fd, _ := big.Install(newf(), 0, false, 1<<20); fd != i {
			t.Fatalf("big table: fd %d, want %d", fd, i)
		}
	}
}
