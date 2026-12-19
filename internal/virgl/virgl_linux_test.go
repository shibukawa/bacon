//go:build amd64 || arm64

package virgl

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/shibukawa/bacon/internal/virgl/wire"
)

// fakeHelper connects a host to answer, which stands for the helper.
func fakeHelper(t *testing.T, answer func(c *wire.Conn, m *wire.Msg)) *host {
	t.Helper()
	p, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	h := newHost(wire.New(p[0], wire.MaxAnswer))
	go h.read()
	c := wire.New(p[1], wire.MaxRequest)
	go func() {
		defer c.Close()
		for {
			m, err := c.Recv()
			if err != nil {
				return
			}
			if m.Seq != 0 {
				answer(c, m)
			}
		}
	}()
	t.Cleanup(h.c.Shutdown)
	return h
}

// When the helper is gone, requests fail and all fences signal: a guest must
// not wait for ever.
func TestHelperEnds(t *testing.T) {
	h := fakeHelper(t, func(c *wire.Conn, m *wire.Msg) {
		if m.Op == wire.OpExport {
			c.Shutdown()
			return
		}
		c.Send(&wire.Msg{Op: m.Op, Seq: m.Seq, FD: wire.NoFD})
	})
	type fence struct {
		ring uint32
		id   uint64
	}
	fences := make(chan fence, 10)
	if err := h.createContext(1, CapsetVenus, "test", func(ring uint32, id uint64) { fences <- fence{ring, id} }); err != nil {
		t.Fatal(err)
	}
	for _, f := range []fence{{0, 1}, {3, 2}, {0, 5}} {
		if err := h.createFence(1, f.ring, f.id); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.createFence(1, maxRings, 6); err == nil {
		t.Error("a fence on a ring that cannot be")
	}
	h.blobs[9] = &blob{size: 4096}
	if _, _, err := h.mapBlob(9); err == nil {
		t.Error("map worked without a helper")
	}
	got := []fence{<-fences, <-fences}
	if !slices.Contains(got, fence{0, 5}) || !slices.Contains(got, fence{3, 2}) {
		t.Errorf("fences %v", got)
	}
	if err := h.createFence(1, 0, 7); err == nil {
		t.Error("a fence without a helper")
	}
}

// A file that is shorter than the resource must not be mapped: touching it
// would kill the container's process.
func TestMapShortFile(t *testing.T) {
	var size int64
	h := fakeHelper(t, func(c *wire.Conn, m *wire.Msg) {
		fd, err := unix.MemfdCreate("test", unix.MFD_CLOEXEC)
		if err != nil {
			t.Error(err)
		}
		defer unix.Close(fd)
		unix.Ftruncate(fd, size)
		c.Send(&wire.Msg{Op: m.Op, Seq: m.Seq, FD: fd, A: [6]uint64{4096}})
	})
	for _, s := range []int64{0, 4096, 8192, 12288} {
		size = s
		h.blobs[1] = &blob{size: 8192}
		_, n, err := h.mapBlob(1)
		if (err == nil) != (s == 12288) || err == nil && n != 8192 {
			t.Errorf("file of %d bytes: %d, %v", s, n, err)
		}
	}
}

// An answer to nothing ends the connection.
func TestAnswerOutOfTurn(t *testing.T) {
	h := fakeHelper(t, func(c *wire.Conn, m *wire.Msg) {
		for range 5 {
			c.Send(&wire.Msg{Op: m.Op, Seq: m.Seq + 1, FD: wire.NoFD})
		}
	})
	if _, err := h.call(&wire.Msg{Op: wire.OpSubmit}); err == nil {
		t.Error("took the answer to another request")
	}
	select {
	case <-h.dead:
	case <-time.After(5 * time.Second):
		t.Error("still connected")
	}
}

func TestHelperEnv(t *testing.T) {
	env := helperEnv([]string{"HOME=/h", "AWS_SECRET_ACCESS_KEY=x", "LD_LIBRARY_PATH=/l", "VK_DRIVER_FILES=/v", "TOKEN=MESA_"})
	for _, want := range []string{"HOME=/h", "LD_LIBRARY_PATH=/l", "VK_DRIVER_FILES=/v"} {
		if !slices.Contains(env, want) {
			t.Errorf("without %s", want)
		}
	}
	if s := strings.Join(env, " "); strings.Contains(s, "SECRET") || strings.Contains(s, "TOKEN") {
		t.Error(s)
	}
}

// TestRenderer uses the real helper ($BACON_GPU_HELPER) with the host's
// virglrenderer and Vulkan.
func TestRenderer(t *testing.T) {
	if os.Getenv("BACON_GPU_HELPER") == "" {
		t.Skip("no BACON_GPU_HELPER")
	}
	if err := Init(); err != nil {
		if errors.Is(err, ErrUnavailable) && os.Getenv("BACON_TEST_GPU") == "" {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	if n := len(Capset(CapsetVenus)); n < 16 {
		t.Fatalf("capset of %d bytes", n)
	}
	if err := CreateContext(1, CapsetVenus, "test", func(uint32, uint64) {}); err != nil {
		t.Fatal(err)
	}
	// Blob 0 is shared memory, which Venus has its rings in.
	const size = 5 << 12
	if err := CreateBlob(1, 1, BlobMemHost3D, BlobFlagMappable, 0, size); err != nil {
		t.Fatal(err)
	}
	p, n, err := Map(1)
	if err != nil {
		t.Fatal(err)
	}
	if n != size {
		t.Errorf("%d bytes mapped", n)
	}
	mem := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&p))), n)
	copy(mem[4096:], "hello")
	f, off := File(1)
	b := make([]byte, 5)
	if _, err := unix.Pread(int(f.Fd()), b, off+4096); err != nil || !bytes.Equal(b, []byte("hello")) {
		t.Errorf("the file has %q, %v", b, err)
	}
	for _, bad := range []error{
		CreateBlob(2, 1, BlobMemHost3D, BlobFlagMappable, 12345, 4096), // no such memory in the context
		CreateBlob(3, 1, BlobMemHost3D, BlobFlagMappable, 0, 1<<60),
		CreateBlob(4, 77, BlobMemHost3D, BlobFlagMappable, 0, 4096), // no such context
		Submit(77, make([]byte, 8)),
		CreateFence(77, 0, 1),
	} {
		if bad == nil {
			t.Error("a bad request worked")
		} else {
			t.Log(bad)
		}
	}
	Unmap(1)
	Unref(1)
	DestroyContext(1)
	if err := CreateContext(2, CapsetVenus, "test", func(uint32, uint64) {}); err != nil {
		t.Errorf("after the bad requests: %v", err)
	}
}
