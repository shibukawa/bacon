package kernel

import (
	"errors"
	"fmt"
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/loader"
)

// TestLoadErrno checks the errors execve reports for what the loader
// returns: a missing interpreter is ENOENT, as on Linux, not ENOEXEC.
func TestLoadErrno(t *testing.T) {
	// loader.Load wraps the errors of the interpreter like this.
	interp := func(err error) error { return fmt.Errorf("interpreter /lib/ld-musl-aarch64.so.1: %w", err) }
	for _, c := range []struct {
		name string
		err  error
		want Errno
	}{
		{"not ELF", loader.ErrNotELF, ENOEXEC},
		{"errno", EACCES, EACCES},
		{"no interpreter", interp(ENOENT), ENOENT},
		{"interpreter not ELF", interp(loader.ErrNotELF), ENOEXEC},
		{"other", errors.New("bad segment"), ENOEXEC},
	} {
		if got := loadErrno(c.err); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
