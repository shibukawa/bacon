package container

import (
	"slices"
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// docker run -u and docker exec give a user the groups of /etc/group, such as
// the one that may use the Docker socket.
func TestUserGroups(t *testing.T) {
	c := &Container{Root: vfs.NewDir(vfs.NewFS(""), 0o755)}
	etc, err := c.MkdirAll("/etc")
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"passwd": "root:x:0:0::/:\nme:x:5:50::/:\n",
		"group":  "root:x:0:\nme:x:50:\ndocker:x:63:me,you\nvideo:x:44:you\nwheel:x:10:root\n",
	} {
		f, err := etc.Create(name, S_IFREG|0o644, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		w, err := f.Writable()
		if err != nil {
			t.Fatal(err)
		}
		w.WriteAt([]byte(text), 0)
	}
	for _, tc := range []struct {
		user string
		gid  uint32
		want []uint32
	}{
		{"me", 50, []uint32{50, 63}}, {"5", 50, []uint32{50, 63}}, {"me:50", 50, []uint32{50}},
		{"", 0, []uint32{0, 10}}, {"77", 0, []uint32{0}},
	} {
		if got, err := c.groups(tc.user, tc.gid); err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%q: %v %v, want %v", tc.user, got, err, tc.want)
		}
	}
}
