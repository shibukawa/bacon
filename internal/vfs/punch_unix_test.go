//go:build darwin || linux

package vfs

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestHostZero zeroes unaligned ranges of a host file: the data reads as
// zeros, the size stays, and the blocks inside are freed.
func TestHostZero(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	data := bytes.Repeat([]byte{0xab}, 1<<20)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	f, _ := os.Open(p)
	f.Sync()
	f.Close()
	blocks := func() int64 {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			return int64(st.Blocks)
		}
		return -1
	}
	before := blocks()
	h := &HostData{Path: p}
	if err := h.Open(true); err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	if err := h.Zero(100, 900<<10); err != nil {
		t.Fatal(err)
	}
	if err := h.Zero(1<<20-10, 10); err != nil {
		t.Fatal(err)
	}
	h.Sync()
	clear(data[100 : 100+900<<10])
	clear(data[1<<20-10:])
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("wrong data after Zero")
	}
	if after := blocks(); after >= before {
		t.Errorf("no blocks freed: %d before, %d after", before, after)
	}
}
