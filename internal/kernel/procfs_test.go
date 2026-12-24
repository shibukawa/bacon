package kernel

import (
	"regexp"
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

func TestRandomUUID(t *testing.T) {
	v4 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	seen := map[string]bool{}
	for i := 0; i < 10000; i++ {
		u := randomUUID()
		if !v4.MatchString(u) {
			t.Fatalf("not a v4 UUID: %q", u)
		}
		if seen[u] {
			t.Fatalf("duplicate UUID: %q", u)
		}
		seen[u] = true
	}
}

func TestBootID(t *testing.T) {
	read := func(k *Kernel, name string) string {
		n := k.procSys().GenDir()["kernel"].GenDir()["random"].GenDir()[name]
		return string(n.Gen())
	}
	a, b := &Kernel{bootID: randomUUID()}, &Kernel{bootID: randomUUID()}
	if got := read(a, "boot_id"); got != a.bootID+"\n" || got != read(a, "boot_id") {
		t.Errorf("boot_id not stable: %q", got)
	}
	if read(a, "boot_id") == read(b, "boot_id") {
		t.Error("boot_id shared between kernels")
	}
	if read(a, "uuid") == read(a, "uuid") {
		t.Error("uuid repeated")
	}
}

// A file of /proc read again from its start has the current contents.
func TestGenFileReread(t *testing.T) {
	n := 0
	ino := genText(func() string { n++; return itoa(n) + "abc" })
	g := &genFile{ino: ino, data: ino.Gen()}
	f := NewFile(g, ino, 0, "")
	read := func(want string) {
		t.Helper()
		b := make([]byte, 2)
		k, err := g.Read(noThread, f, b)
		if err != nil || string(b[:k]) != want {
			t.Errorf("got %q %v, want %q", b[:k], err, want)
		}
	}
	read("1a")
	read("bc")
	read("")
	g.Seek(f, 0, 0)
	read("2a")
	read("bc")
}

// /proc/self/fd/N of an O_PATH descriptor is the inode itself, whatever it
// is: Android's init chmods the sockets it binds so (bionic's fchmodat with
// AT_SYMLINK_NOFOLLOW), and a copy would take the mode in their place.
func TestMagicForPath(t *testing.T) {
	fs := vfs.NewFS("")
	sock := vfs.NewInode(fs, S_IFSOCK|0o755)
	f := NewFile(&pathFile{ino: sock}, sock, O_PATH, "/dev/socket/x")
	if got := magicFor(f); got != sock {
		t.Errorf("O_PATH socket resolves to %p (mode %o), want the socket", got, got.Mode)
	}
}
