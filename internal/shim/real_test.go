package shim

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/httptap"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/otlp"
	"github.com/shibukawa/bacon/internal/whptest"
)

// realImage returns an image with the program testdata/prog and other files.
func realImage(t *testing.T, prog string, files ...tar.Header) (*image.Store, *image.Image) {
	t.Helper()
	exe := filepath.Join(t.TempDir(), prog)
	cmd := exec.Command("go", "build", "-o", exe, ".")
	cmd.Dir = filepath.Join("..", "..", "testdata", prog)
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot build test binary: %v\n%s", err, out)
	}
	bin, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	im := &image.Image{}
	diff, _, err := store.AddLayer(func(w io.Writer) error {
		tw := tar.NewWriter(w)
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: prog, Mode: 0o755, Size: int64(len(bin))}); err != nil {
			return err
		}
		tw.Write(bin)
		for _, h := range files {
			// Regular files contain their name.
			if h.Typeflag == tar.TypeReg {
				h.Size = int64(len(h.Name))
			}
			if err := tw.WriteHeader(&h); err != nil {
				return err
			}
			if h.Typeflag == tar.TypeReg {
				io.WriteString(tw, h.Name)
			}
		}
		return tw.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	im.Config.RootFS.DiffIDs = []string{diff}
	return store, im
}

// TestRealContainers runs two containers on the hypervisor at the same time,
// which is impossible in one process.
func TestRealContainers(t *testing.T) {
	whptest.Need(t)
	store, im := realImage(t, "cat")
	t.Setenv(roleEnv, "real")
	type ctr struct {
		s     *Shim
		p     *Process
		stdin *io.PipeWriter
		out   bytes.Buffer
	}
	var cs [2]ctr
	for i := range cs {
		c := &cs[i]
		id := strings.Repeat(string(rune('a'+i)), 64)
		var err error
		if c.s, err = Launch(store.Root, id, false, Label{}); err != nil {
			t.Fatal(err)
		}
		defer c.s.Close()
		r, w := io.Pipe()
		defer r.Close()
		c.stdin = w
		c.p, err = c.s.Start(container.Spec{Image: im, Cmd: []string{"/cat", id[:1]}, RAM: 256 << 20, Stdin: r, Stdout: &c.out, Stderr: &c.out}, false)
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := range cs {
		c := &cs[i]
		io.WriteString(c.stdin, "both run\n")
		var out bytes.Buffer
		e, err := c.s.Exec(container.ExecSpec{Argv: []string{"/cat", "x", "y"}, Stdout: &out, Stderr: &out})
		if err != nil {
			t.Fatal(err)
		}
		if code := result(t, e); code != 3 || out.String() != "[x y]\n" {
			t.Errorf("exec: %d %q", code, out.String())
		}
	}
	for i := range cs {
		c := &cs[i]
		c.stdin.Close()
		if code := result(t, c.p); code != 2 || c.out.String() != "["+string(rune('a'+i))+"]\nboth run\n" {
			t.Errorf("container %d: %d %q", i, code, c.out.String())
		}
	}
}

// TestRestartKeepsFiles stops and starts a container: all changes to its
// files must survive, unless they are in memory (Spec.MemFS). In a third case
// each run is in a new process, as after a restart of the server.
func TestRestartKeepsFiles(t *testing.T) {
	whptest.Need(t)
	var files []tar.Header
	for _, name := range []string{"img/", "img/deldir/", "img/deldir/x", "img/delete", "img/dir/", "img/dir/x", "img/edit", "img/link", "img/meta", "img/rename"} {
		h := tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, ModTime: time.Unix(1e9, 0)}
		if strings.HasSuffix(name, "/") {
			h.Typeflag, h.Mode = tar.TypeDir, 0o755
		}
		files = append(files, h)
	}
	store, im := realImage(t, "keepfs", files...)
	const changed = `/img 40755 0:0 links=3 ""
/img/edit 100644 0:0 links=1 "img/edit+more"
/img/link 100644 0:0 links=2 "img/link"
/img/linked 100644 0:0 links=2 "img/link"
/img/meta 104750 12:34 links=1 "img/meta" user.note="a\x00b"
/img/moved 40755 0:0 links=2 ""
/img/moved/x 100644 0:0 links=1 "img/dir/x"
/img/renamed 100644 0:0 links=1 "img/rename"
/new 40755 0:0 links=3 ""
/new/Case 100644 0:0 links=1 "upper"
/new/case 100644 0:0 links=1 "lower"
/new/fifo 10600 0:0 links=1 ""
/new/file 100640 0:0 links=2 "one"
/new/sub 42710 5:6 links=2 "" user.dir="d"
/new/sub/hard 100640 0:0 links=2 "one"
/new/sub/soft 120777 0:0 links=1 "../file"
/new/target 100644 0:0 links=1 "replaces"
`
	mtime := regexp.MustCompile(` mtime=\d+\n`)

	t.Setenv(roleEnv, "real")
	for _, mode := range []string{"Disk", "MemFS", "NewProcess"} {
		t.Run(mode, func(t *testing.T) {
			mem, renew := mode == "MemFS", mode == "NewProcess"
			id := strings.Repeat("a", 64)
			launch := func() *Shim {
				t.Helper()
				s, err := Launch(store.Root, id, renew, Label{})
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			s := launch()
			defer func() {
				s.Close()
				if _, err := os.Stat(containerDir(store.Root, id)); !os.IsNotExist(err) {
					t.Error("files left:", err)
				}
			}()
			start := func(stdout io.Writer, argv ...string) *Process {
				t.Helper()
				if renew {
					// The next one has to wait for the end of this one.
					go s.Leave()
					s = launch()
				}
				p, err := s.Start(container.Spec{Image: im, Cmd: append([]string{"/keepfs"}, argv...), RAM: 256 << 20, MemFS: mem, Stdout: stdout, Stderr: stdout}, false)
				if err != nil {
					t.Fatal(err)
				}
				return p
			}
			run := func(argv ...string) string {
				t.Helper()
				var out bytes.Buffer
				if code := result(t, start(&out, argv...)); code != 0 {
					t.Fatalf("%v: exit code %d: %s", argv, code, out.String())
				}
				return out.String()
			}

			image := run("list")
			was := run("change")
			if got := mtime.ReplaceAllString(was, "\n"); got != changed {
				t.Fatalf("after the changes:\n%s\nwant:\n%s", got, changed)
			}
			if !strings.Contains(was, `/new/file 100640 0:0 links=2 "one" mtime=1234567890123456789`) {
				t.Errorf("modification time not set:\n%s", was)
			}
			want := was
			if mem {
				// Unpacking the image again sets new times for directories.
				want = mtime.ReplaceAllString(image, "\n")
			}
			for i := range 2 {
				got := run("list")
				if mem {
					got = mtime.ReplaceAllString(got, "\n")
				}
				if got != want {
					t.Fatalf("restart %d:\n%s\nwant:\n%s", i+1, got, want)
				}
			}

			// New files must not take the place of the old ones, also when
			// the container is killed.
			out := &readyWriter{ready: make(chan struct{})}
			p := start(out, "wait", "/img/late")
			waitFor(t, "the container", out.ready)
			if !renew { // else it runs until the server ends
				s.Kill()
				result(t, p)
			}
			got := run("list")
			if late := strings.Contains(got, `/img/late 100644 0:0 links=1 "late"`); late == mem {
				t.Errorf("after a kill:\n%s", got)
			}
			if !mem && !strings.HasSuffix(got, was[strings.Index(was, "/new "):]) {
				t.Errorf("after a kill:\n%s\nwant:\n%s", got, was)
			}
		})
	}
}

// readyWriter closes ready at the first write.
type readyWriter struct {
	once  sync.Once
	ready chan struct{}
}

func (w *readyWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.ready) })
	return len(p), nil
}

// TestRealSubnets connects two containers on two networks, one of which has a
// subnet of its own.
func TestRealSubnets(t *testing.T) {
	whptest.Need(t)
	store, im := realImage(t, "peer")
	t.Setenv(roleEnv, "real")
	ln, err := net.Listen("tcp", "127.0.0.1:0") // the host, at the subnet's gateway
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			io.WriteString(c, "host")
			c.Close()
		}
	}()
	_, hostPort, _ := net.SplitHostPort(ln.Addr().String())

	ip := netip.MustParseAddr
	start := func(id string, out io.Writer, peers []kernel.Peer, args ...string) (*Process, string) {
		t.Helper()
		s, err := Launch(store.Root, strings.Repeat(id, 64), false, Label{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		token := strings.Repeat(id, 2*kernel.PeerTokenLen)
		p, err := s.Start(container.Spec{Image: im, Cmd: append([]string{"/peer"}, args...), RAM: 256 << 20, Stdout: out, Stderr: out,
			Network: &kernel.NetworkSpec{IP: peers[0].IP, Token: token, Peers: peers}}, false)
		if err != nil {
			t.Fatal(err)
		}
		return p, token
	}
	gw := ip("172.30.5.1")
	var mu sync.Mutex
	var srvOut, out bytes.Buffer
	srv, token := start("a", lockedWriter{&mu, &srvOut}, []kernel.Peer{
		{IP: ip("172.30.5.10"), Bits: 24, Gateway: gw}, {IP: ip("10.89.0.5")}}, "serve")
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		mu.Lock()
		s := srvOut.String()
		mu.Unlock()
		if strings.Contains(s, "ready") {
			if !strings.Contains(s, "172.30.5.10/24 10.89.0.5/16]") {
				t.Error(s)
			}
			break
		}
		if time.Now().After(end) {
			t.Fatalf("server: %q", s)
		}
	}
	client, _ := start("b", &out, []kernel.Peer{
		{IP: ip("10.89.0.6")}, {IP: ip("172.30.5.2"), Bits: 24, Gateway: gw},
		{IP: ip("172.30.5.10"), Names: []string{"db"}, Addr: srv.PeerAddr, Token: token},
		{IP: ip("10.89.0.5"), Names: []string{"shared"}, Addr: srv.PeerAddr, Token: token},
	}, "ask", "db:7000", "shared:7000", "172.30.5.99:7000", "172.30.5.1:"+hostPort)
	if code := result(t, client); code != 0 {
		t.Error("exit code", code)
	}
	got := out.String()
	for _, want := range []string{
		"10.89.0.6/16 172.30.5.2/24]",
		"tcp db:7000: at 172.30.5.10 from 172.30.5.2\n", "udp db:7000: from 172.30.5.2\n",
		"tcp shared:7000: at 10.89.0.5 from 10.89.0.6\n", "udp shared:7000: from 10.89.0.6\n",
		"tcp 172.30.5.99:7000 error\n", "tcp 172.30.5.1:" + hostPort + ": host\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
}

// TestRealSharedNetwork runs a container with the network of another one
// (--network=container:NAME): they use the same addresses and ports.
func TestRealSharedNetwork(t *testing.T) {
	whptest.Need(t)
	store, im := realImage(t, "peer")
	t.Setenv(roleEnv, "real")
	addr := netip.MustParseAddr("10.89.0.5")
	token := func(id string) string { return strings.Repeat(id, 2*kernel.PeerTokenLen) }
	var mu sync.Mutex
	stdin := map[string]io.Reader{}
	start := func(id string, peers []kernel.Peer, args ...string) (*Shim, *Process, func(string) string) {
		t.Helper()
		s, err := Launch(store.Root, strings.Repeat(id, 64), false, Label{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		var out bytes.Buffer
		w := lockedWriter{&mu, &out}
		p, err := s.Start(container.Spec{Image: im, Cmd: append([]string{"/peer"}, args...), RAM: 256 << 20, Stdin: stdin[id], Stdout: w, Stderr: w,
			Network: &kernel.NetworkSpec{IP: peers[0].IP, Token: token(id), Peers: peers}}, false)
		if err != nil {
			t.Fatal(err)
		}
		return s, p, func(want string) string {
			t.Helper()
			for end := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				mu.Lock()
				s := out.String()
				mu.Unlock()
				if strings.Contains(s, want) {
					return s
				}
				if time.Now().After(end) {
					t.Fatalf("%s: no %q in %q", id, want, s)
				}
			}
		}
	}
	self := kernel.Peer{IP: addr}
	owner, op, oout := start("a", []kernel.Peer{self}, "serve")
	oout("ready")
	// The sharer asks once the owner knows it: before that, the owner's answers
	// to its datagrams have nowhere to go, and on a slow machine all its tries
	// of a second each could fall there.
	ask, asked := io.Pipe()
	stdin["b"] = ask
	sharer, sp, sout := start("b", []kernel.Peer{self, {Addr: op.PeerAddr, Token: token("a"), Shared: true}},
		"share", "127.0.0.1:7000", "10.89.0.5:7000", "127.0.0.1:7009")
	owner.SetPeers([]kernel.Peer{self, {Addr: sp.PeerAddr, Token: token("b"), Shared: true}})
	sout("taken:")
	go asked.Write([]byte("ask\n"))
	got := sout("ready")
	for _, want := range []string{
		"taken: true true\n",
		"tcp 127.0.0.1:7000: at 127.0.0.1 from 127.0.0.1\n", "udp 127.0.0.1:7000: from 127.0.0.1\n",
		"tcp 10.89.0.5:7000: at 10.89.0.5 from 10.89.0.5\n", "udp 10.89.0.5:7000: from 10.89.0.5\n",
		"tcp 127.0.0.1:7009 error\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	// What others send to the address reaches both.
	_, cp, cout := start("c", []kernel.Peer{{IP: netip.MustParseAddr("10.89.0.6")},
		{IP: addr, Names: []string{"app"}, Addr: op.PeerAddr, Token: token("a")}}, "ask", "app:7000", "app:7001")
	sharer.SetPeers([]kernel.Peer{self, {Addr: op.PeerAddr, Token: token("a"), Shared: true},
		{IP: netip.MustParseAddr("10.89.0.6"), Addr: cp.PeerAddr, Token: token("c")}})
	if code := result(t, cp); code != 0 {
		t.Error("exit code", code)
	}
	for _, want := range []string{
		"tcp app:7000: at 10.89.0.5 from 10.89.0.6\n", "udp app:7000: from 10.89.0.6\n",
		"tcp app:7001: at 10.89.0.5 from 10.89.0.6\n", "udp app:7001: from 10.89.0.6\n",
	} {
		cout(want)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// TestRealFiles copies files into and out of a container before its first
// start, while it runs, and after its end.
// TestRealBindFile binds one file of a host directory that the container
// must not see otherwise. The process of the container is confined to what it
// binds (package lockdown), so the file has to be found without listing the
// directory, which it may not read.
func TestRealBindFile(t *testing.T) {
	whptest.Need(t)
	store, im := realImage(t, "keepfs")
	t.Setenv(roleEnv, "real")
	dir := t.TempDir()
	host := filepath.Join(dir, "config.txt")
	if err := os.WriteFile(host, []byte("bound\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "secret.txt"), []byte("not for the container\n"), 0o600)
	s, err := Launch(store.Root, strings.Repeat("b", 64), false, Label{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var out bytes.Buffer
	p, err := s.Start(container.Spec{Image: im, Cmd: []string{"/keepfs", "cat", "/etc/app.conf"}, RAM: 256 << 20, Stdout: &out, Stderr: &out,
		Binds: []container.Bind{{Host: host, Guest: "/etc/app.conf", ReadOnly: true}}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if code := result(t, p); code != 0 || out.String() != "bound\n" {
		t.Errorf("cat of the bound file: %d %q", code, out.String())
	}
}

func TestRealFiles(t *testing.T) {
	whptest.Need(t)
	store, im := realImage(t, "keepfs", tar.Header{Typeflag: tar.TypeDir, Name: "img/", Mode: 0o755})
	t.Setenv(roleEnv, "real")
	host := t.TempDir()
	s, err := Launch(store.Root, strings.Repeat("a", 64), true, Label{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	spec := container.Spec{Image: im, Cmd: []string{"/keepfs", "wait", "/img/late"}, RAM: 256 << 20, Binds: []container.Bind{{Host: host, Guest: "/img/bind"}}}
	files := func(op, path string, in io.Reader) (string, string) {
		t.Helper()
		var out, errs bytes.Buffer
		p, err := s.Files(spec, container.FilesRequest{Op: op, Path: path}, in, &out, &errs)
		if err != nil {
			t.Fatal(err)
		}
		result(t, p)
		return out.String(), errs.String()
	}
	put := func(dir, name string) {
		t.Helper()
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o640, Size: int64(len(name))})
		io.WriteString(tw, name)
		tw.Close()
		if _, e := files(container.FilesPut, dir, &b); e != "" {
			t.Fatal(dir, name, e)
		}
	}
	want := func(path string) {
		t.Helper()
		out, e := files(container.FilesGet, path, nil)
		if e != "" {
			t.Fatal(path, e)
		}
		tr := tar.NewReader(strings.NewReader(out))
		h, err := tr.Next()
		if err != nil {
			t.Fatal(path, err)
		}
		if b, _ := io.ReadAll(tr); string(b) != h.Name || !strings.HasSuffix(path, "/"+h.Name) {
			t.Errorf("%s: %s contains %q", path, h.Name, b)
		}
	}

	put("/img", "created")
	put("/img/bind", "bound")
	if b, _ := os.ReadFile(filepath.Join(host, "bound")); string(b) != "bound" {
		t.Errorf("bind mount of a stopped container: %q", b)
	}
	out := &readyWriter{ready: make(chan struct{})}
	spec.Stdout, spec.Stderr = out, out
	p := start(t, s, spec)
	waitFor(t, "the container", out.ready)
	want("/img/created")
	put("/img", "running")
	want("/img/running")
	want("/img/bind/bound")
	s.Kill()
	result(t, p)
	put("/img", "stopped")
	if _, e := files(container.FilesStat, "/img/none", nil); e != "ENOENT" {
		t.Errorf("missing file: %q", e)
	}
	// All of them are there in a new process.
	s.Leave()
	if s, err = Launch(store.Root, strings.Repeat("a", 64), true, Label{}); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"created", "running", "stopped"} {
		want("/img/" + f)
	}
}

// TestSpans sends traces from a container to the default addresses of
// OpenTelemetry.
func TestSpans(t *testing.T) {
	whptest.Need(t)
	store, im := realImage(t, "otlp")
	t.Setenv(roleEnv, "real")
	run := func(receive bool, argv ...string) (string, []otlp.Span) {
		s, err := Launch(store.Root, strings.Repeat("c1", 32), false, Label{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		got := make(chan otlp.Batch, 10)
		if receive {
			s.OnSpans(func(b otlp.Batch) { got <- b })
		}
		var out bytes.Buffer
		p, err := s.Start(container.Spec{Image: im, Cmd: append([]string{"/otlp"}, argv...), RAM: 256 << 20, Stdout: &out, Stderr: &out}, false)
		if err != nil {
			t.Fatal(err)
		}
		<-p.Done()
		var spans []otlp.Span
		for {
			select {
			case b := <-got:
				spans = append(spans, b.Spans...)
				continue
			case <-time.After(300 * time.Millisecond):
			}
			return out.String(), spans
		}
	}

	out, spans := run(true)
	if want := "http localhost 200 \"\"\nhttp 127.0.0.1 200 \"\"\nhttp [::1] 200 \"\"\ngrpc <nil>\n"; out != want {
		t.Errorf("output %q, want %q", out, want)
	}
	if len(spans) != 4 {
		t.Errorf("%d spans: %+v", len(spans), spans)
	}
	for _, s := range spans {
		// 300 µs of work could not be measured with a coarse clock. It may
		// take much longer on a busy host: macOS CI runs the guest in the
		// stub process of a VM, where one took 126 ms.
		if d := time.Duration(s.End - s.Start); d < 300*time.Microsecond || d > time.Second || d%time.Millisecond == 0 {
			t.Errorf("span of %v", d)
		}
		if off := time.Since(time.Unix(0, s.End)); off < -20*time.Millisecond || off > time.Minute {
			t.Errorf("span ended %v ago", off)
		}
	}
	// A program of the container comes first.
	out, spans = run(true, "listen")
	if !strings.HasPrefix(out, "http localhost 200 \"own\"\nhttp 127.0.0.1 200 \"own\"\n") || len(spans) == 0 || spans[len(spans)-1].Name != "grpc-req" {
		t.Errorf("with its own listener: %q, %+v", out, spans)
	}
	if out, _ := run(false); strings.Count(out, "connection refused") != 4 {
		t.Errorf("without a receiver: %q", out)
	}
}

// TestCollector passes a span on from a container that listens on the ports of
// the receiver, and looks for requests with a trace.
func TestCollector(t *testing.T) {
	whptest.Need(t)
	store, im := realImage(t, "otlp")
	t.Setenv(roleEnv, "real")
	s, err := Launch(store.Root, strings.Repeat("c2", 32), false, Label{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, seen := make(chan otlp.Batch, 10), make(chan []kernel.Sighting, 10)
	s.OnSpans(func(b otlp.Batch) { got <- b })
	s.OnSightings(func(l []kernel.Sighting) { seen <- l })
	out := &readyWriter{ready: make(chan struct{})}
	p, err := s.Start(container.Spec{
		Image: im, Cmd: []string{"/otlp", "collect"}, RAM: 256 << 20, Stdout: out, Stderr: out, Publish: map[uint16]string{80: "127.0.0.1:0", 81: "127.0.0.1:0"},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the collector", out.ready)
	select {
	case b := <-got:
		if !b.Relayed || len(b.Spans) != 1 || b.Spans[0].Name != "passedon" || b.Spans[0].From == nil || b.Spans[0].From.Host != "elsewhere" {
			t.Errorf("%+v", b)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the span did not arrive")
	}

	ports, _, err := s.Ports()
	if err != nil {
		t.Fatal(err)
	}
	get := func(n int) {
		q, _ := http.NewRequest("GET", "http://"+ports[80]+"/", nil)
		q.Header.Set("traceparent", fmt.Sprintf("00-%032x-%016x-01", n, n))
		res, err := http.DefaultClient.Do(q)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if string(b) != "own" {
			t.Errorf("answer %q", b)
		}
	}
	cc, err := grpc.NewClient(ports[81], grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	call := func(n int) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ctx = metadata.AppendToOutgoingContext(ctx, "traceparent", fmt.Sprintf("00-%032x-%016x-01", n, n))
		if _, err := healthpb.NewHealthClient(cc).Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	get(1) // nobody looks yet
	call(1)
	s.Watch()
	// The answer to another request shows that the container is watched.
	if _, err := s.Stats(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	asks := map[int]string{2: "GET /", 3: " "}                // gRPC sent the path before anybody looked
	for n, send := range map[int]func(int){2: get, 3: call} { // on the same connections
		start := time.Now()
		send(n)
		select {
		case l := <-seen:
			x := l[0]
			if len(l) != 1 || x.Trace != fmt.Sprintf("%032x", n) || x.Parent != fmt.Sprintf("%016x", n) || x.From != kernel.NewNetConfig().Gateway || x.Method+" "+x.Path != asks[n] {
				t.Errorf("%d: %+v", n, l)
			}
			if d := time.Unix(0, x.At).Sub(start); d < -time.Millisecond || d > time.Second {
				t.Errorf("%d: seen after %v", n, d)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("request %d was not seen", n)
		}
	}
	time.Sleep(50 * time.Millisecond)
	end := time.Now()
	used, err := s.UsedIn([][2]int64{{start.UnixNano(), end.UnixNano()}, {start.Add(-time.Hour).UnixNano(), end.UnixNano()}})
	if err != nil || used[0] == nil || used[0].CPU <= 0 || used[0].CPU > int64(end.Sub(start))*int64(runtime.NumCPU()) || used[1] != nil {
		t.Errorf("used %+v, %v", used, err)
	}

	// Files on their way to the container.
	files, requests := make(chan httptap.File, 10), make(chan httptap.File, 10)
	s.OnFile(func(f httptap.File) {
		if f.Kind == httptap.KindRequest {
			requests <- f
		} else {
			files <- f
		}
	})
	send := func() string {
		body := strings.Repeat(fmt.Sprintln(time.Now().UnixNano()), 10000) // more than a message has
		q, _ := http.NewRequest("PUT", "http://"+ports[80]+"/dir/x.csv?key=1", strings.NewReader(body))
		res, err := http.DefaultClient.Do(q)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return body
	}
	send() // nobody wants it
	s.KeepFiles(t.TempDir(), true)
	if _, err := s.Stats(); err != nil {
		t.Fatal(err)
	}
	body := send()
	var r httptap.File
	select {
	case r = <-requests:
		if r.Method != "PUT" || r.Path != "/dir/x.csv" || r.Query != "key=1" || r.Status != 200 || r.BodySize != int64(len(body)) {
			t.Errorf("request %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Error("the request was not seen")
	}
	select {
	case f := <-files:
		b, err := s.File(f.ID)
		if f.Name != "x.csv" || f.Path != "/dir/x.csv" || f.Status != 200 || !f.Upload || f.Kind != "csv" || f.Size != int64(len(body)) || string(b) != body || err != nil || f.Exchange != r.ID {
			t.Errorf("%+v, %d bytes, %v", f, len(b), err)
		}
		s.ForgetFiles()
		if _, err := s.File(f.ID); err == nil {
			t.Error("the file is still there")
		}
	case <-time.After(5 * time.Second):
		t.Error("the file was not seen")
	}
	if len(files) > 0 || len(requests) > 0 {
		t.Errorf("more: %d files, %d requests", len(files), len(requests))
	}
	s.Kill()
	<-p.Done()
}

// TestRealOOMKilled runs a container out of memory: its main process says so
// (State.OOMKilled), and a run that ends normally says not.
func TestRealOOMKilled(t *testing.T) {
	whptest.Need(t)
	store, im := realImage(t, "oomhog")
	t.Setenv(roleEnv, "real")
	s, err := Launch(store.Root, strings.Repeat("d", 64), false, Label{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, tt := range []struct {
		args []string
		oom  bool
	}{{nil, true}, {[]string{"quit"}, false}} {
		var out bytes.Buffer
		p, err := s.Start(container.Spec{Image: im, Cmd: append([]string{"/oomhog"}, tt.args...), RAM: 64 << 20, MemFS: true, Stdout: &out, Stderr: &out}, false)
		if err != nil {
			t.Fatal(err)
		}
		code := result(t, p)
		if p.OOMKilled() != tt.oom {
			t.Errorf("%v: exit %d, OOMKilled %v, want %v; output %q", tt.args, code, p.OOMKilled(), tt.oom, out.String())
		}
	}
}
