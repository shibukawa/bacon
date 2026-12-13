//go:build windows

package kernel

import (
	"testing"

	. "github.com/shibukawa/tct/internal/linux"
	"github.com/shibukawa/tct/internal/vfs"
)

func TestIOCount(t *testing.T) {
	p := &Process{k: &Kernel{}}
	p.countCall(SYS_READ, 10)
	p.countCall(SYS_PREADV, 5)
	p.countCall(SYS_READ, errno(EAGAIN))
	p.countCall(SYS_WRITEV, 7)
	p.countCall(SYS_SENDFILE, 100)
	p.countCall(SYS_CLOSE, 0)
	p.fileRead(4096)
	p.fileWrote(50)
	const want = "rchar: 115\nwchar: 107\nsyscr: 3\nsyscw: 2\nread_bytes: 4096\nwrite_bytes: 50\ncancelled_write_bytes: 0\n"
	if got := p.ioText(); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	if u := p.k.Usage(); u.ReadBytes != 4096 || u.Reads != 1 || u.WriteBytes != 50 || u.Writes != 1 {
		t.Errorf("usage of the container: %+v", u)
	}
	if !inMemory(&vfs.MemData{}) || inMemory(&vfs.BlobData{}) {
		t.Error("files in memory are not told from others")
	}
}
