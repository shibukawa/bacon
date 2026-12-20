package shim

import (
	"fmt"
	"io"
	"time"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/image"
)

// Files copies files into or out of the container, which need not run or have
// run. It works like a process in the container: errors are on stderr, with
// exit code 1.
func (s *Shim) Files(spec container.Spec, f container.FilesRequest, stdin io.Reader, stdout, stderr io.Writer) (*Process, error) {
	spec.Binds = s.files.share(spec.Binds)
	return s.start(message{
		Op: opFiles, Files: &f,
		Start: &startRequest{Root: s.root, Cache: image.CacheFor(s.root), ID: s.id, Spec: spec, Trace: spec.Trace != nil, Keep: s.keep},
	}, stdin, stdout, stderr)
}

func (g *realGuest) files(r *startRequest, f container.FilesRequest, stdin io.Reader, stdout, stderr io.Writer) process {
	p := &filesProcess{ended: make(chan struct{})}
	go func() {
		defer close(p.ended)
		if err := g.copyFiles(r, f, stdin, stdout); err != nil {
			fmt.Fprint(stderr, err)
			p.code = 1
		}
	}()
	return p
}

func (g *realGuest) copyFiles(r *startRequest, f container.FilesRequest, stdin io.Reader, stdout io.Writer) error {
	for {
		g.mu.Lock()
		if g.running() != nil {
			// Not locked meanwhile: a slow client must not keep the
			// container from ending.
			c := g.c
			g.mu.Unlock()
			err := c.Files(f, true, stdin, stdout)
			if f.Op == container.FilesPut {
				g.mu.Lock()
				if g.c == c && g.stopped { // it ended and was saved before
					g.unsaved = true
					g.save()
				}
				g.mu.Unlock()
			}
			return err
		}
		if g.c == nil || g.c.M == nil {
			break
		}
		g.mu.Unlock() // it is just ending
		time.Sleep(10 * time.Millisecond)
	}
	defer g.mu.Unlock()
	if g.c == nil {
		if err := g.open(r); err != nil {
			return err
		}
		g.stopped = true
	} else {
		g.c.Spec = r.Spec
	}
	err := g.c.Files(f, false, stdin, stdout)
	if f.Op == container.FilesPut {
		g.unsaved = true
		g.save()
	}
	return err
}

type filesProcess struct {
	ended chan struct{}
	code  int
}

func (p *filesProcess) pid() int              { return 0 }
func (p *filesProcess) resize(_, _ uint16)    {}
func (p *filesProcess) killGroup()            {}
func (p *filesProcess) done() <-chan struct{} { return p.ended }
func (p *filesProcess) wait() int             { return p.code }
