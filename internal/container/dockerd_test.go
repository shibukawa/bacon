package container

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/nest"
	"github.com/shibukawa/bacon/internal/vfs"
	"github.com/shibukawa/bacon/internal/whptest"
)

// TestDockerd runs testdata/indocker: in a privileged container bacon answers
// in place of dockerd, and scripts can prepare the container for it.
func TestDockerd(t *testing.T) {
	stopped := make(chan struct{}, 2)
	out := runGuestGoWith(t, "indocker", func(s *Spec) {
		caps, err := kernel.ContainerCaps(true, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		s.Caps, s.Privileged = &caps, true
		s.HostDial = func(what string, c net.Conn) {
			defer c.Close()
			if what != nest.Control {
				b, _ := io.ReadAll(c)
				io.WriteString(c, what+" "+string(b))
				return
			}
			ctl := nest.NewConn(c)
			ctl.Send(nest.Message{ID: 7, Listen: "0.0.0.0:8080"})
			for {
				m, err := ctl.Receive()
				switch {
				case err != nil:
					return
				case m.Stop:
					stopped <- struct{}{}
					return
				case m.ID == 7:
					// The second one, which fails later, finds it in use.
					ctl.Send(nest.Message{Ready: true})
				}
			}
		}
	})
	if out != "ok\n" {
		t.Fatalf("output %q", out)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Error("it did not ask to stop the containers")
	}
}

// A container that mounts the Docker socket can be forked: the copy gets a
// socket of its own.
func TestCheckpointDockerSocket(t *testing.T) {
	whptest.Need(t)
	store, err := image.Open(image.DefaultRoot())
	if err != nil {
		whptest.Skip(t, err)
	}
	im, err := store.Lookup("alpine")
	if err != nil {
		whptest.Skip(t, "needs the alpine image:", err)
	}
	const path = "/var/run/docker.sock"
	spec := Spec{
		Image: im, RAM: 256 << 20, MemFS: true, Stdout: io.Discard, Stderr: io.Discard,
		Cmd: []string{"sleep", "100"}, ReadOnlyRoot: true, DockerSockets: []string{path}, Docker: func(c net.Conn) { c.Close() },
	}
	c, err := Create(store, testID(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Remove()
	defer c.Close()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	socket := func(c *Container) any {
		n, err := vfs.Walker{Root: c.Root}.Lookup(c.Root, path, true)
		if err != nil {
			t.Fatal(err)
		}
		return n.Socket
	}
	id := testID()
	ck, err := checkpointCopy(c, store, id)
	if err != nil {
		t.Fatal(err)
	}
	first := socket(c)
	c.Close() // WHP runs one container per process
	r, err := Restore(store, id, spec, ckFile(store, id, ck))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Remove()
	defer r.Close()
	if second := socket(r); first == nil || second == nil || first == second {
		t.Errorf("sockets %p and %p", first, second)
	}
}
