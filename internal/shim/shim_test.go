package shim

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/otlp"
)

// The tests start this program again as the child. It serves a fakeGuest, so
// the protocol is tested without the hypervisor.

const roleEnv = "BACON_SHIM_TEST_ROLE"

func TestMain(m *testing.M) {
	switch os.Getenv(roleEnv) {
	case "shim":
		out := os.Stdout
		os.Stdout = os.Stderr
		serve(os.Stdin, out, &fakeGuest{}, func() {})
		return
	case "real":
		os.Exit(Serve())
	case "server": // of TestServerDies
		os.Setenv(roleEnv, "shim")
		Command = []string{os.Args[0]}
		s, err := Launch(os.Args[1], "c1", false, Label{})
		if err == nil {
			_, err = s.Start(spec("wait"), false)
		}
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		fmt.Println(s.PID())
		select {}
	}
	os.Setenv(roleEnv, "shim")
	Command = []string{os.Args[0]}
	os.Exit(m.Run())
}

func spec(argv ...string) container.Spec {
	return container.Spec{Cmd: argv, Stdout: io.Discard, Stderr: io.Discard}
}

type fakeGuest struct {
	mu   sync.Mutex
	dir  string
	keep bool
	main *fakeProcess
	runs int
}

type fakeProcess struct {
	id      int
	ended   chan struct{}
	signals chan int
	sizes   chan [2]uint16
	code    int
}

func (p *fakeProcess) pid() int                 { return p.id }
func (p *fakeProcess) done() <-chan struct{}    { return p.ended }
func (p *fakeProcess) wait() int                { return p.code }
func (p *fakeProcess) killGroup()               { p.signals <- 9 }
func (p *fakeProcess) resize(rows, cols uint16) { p.sizes <- [2]uint16{rows, cols} }

func (g *fakeGuest) start(r *startRequest) (process, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.dir, g.keep = filepath.Join(r.Root, "containers", r.ID), r.Keep
	if err := os.MkdirAll(g.dir, 0o755); err != nil {
		return nil, err
	}
	g.runs++
	p, err := g.run(1, r.Spec.Cmd, r.Spec.Stdin, r.Spec.Stdout, r.Spec.Stderr)
	if err != nil {
		return nil, err
	}
	g.main = p
	return p, nil
}

func (g *fakeGuest) peerAddr() string         { return "" }
func (g *fakeGuest) setPeers(p []kernel.Peer) {}

func (g *fakeGuest) exec(e container.ExecSpec) (process, error) {
	p, err := g.run(2, e.Argv, e.Stdin, e.Stdout, e.Stderr)
	if err != nil {
		return nil, err // not p: that would be a non-nil interface
	}
	return p, nil
}

func (g *fakeGuest) run(id int, argv []string, stdin io.Reader, stdout, stderr io.Writer) (*fakeProcess, error) {
	p := &fakeProcess{id: id, ended: make(chan struct{}), signals: make(chan int, 1), sizes: make(chan [2]uint16, 1)}
	var f func() int
	switch argv[0] {
	case "exit":
		n, _ := strconv.Atoi(argv[1])
		f = func() int { return n }
	case "cat":
		f = func() int {
			if stdin == nil {
				return 3
			}
			if _, err := io.Copy(stdout, stdin); err != nil {
				return 1
			}
			return 0
		}
	case "order":
		f = func() int {
			for i := range 500 {
				fmt.Fprintf(stdout, "%d\n", 2*i)
				fmt.Fprintf(stderr, "%d\n", 2*i+1)
			}
			return 0
		}
	case "flood":
		f = func() int {
			b := make([]byte, 100_000)
			for {
				if _, err := stdout.Write(b); err != nil {
					return 141
				}
			}
		}
	case "wait":
		f = func() int { return 128 + <-p.signals }
	case "size":
		f = func() int {
			s := <-p.sizes
			fmt.Fprintf(stdout, "%d %d", s[0], s[1])
			return 0
		}
	case "runs":
		f = func() int { return g.runs }
	case "crash": // before the reply to the request
		crash()
	case "crash later": // when killed, so after the reply
		f = func() int {
			<-p.signals
			crash()
			return 0
		}
	default:
		return nil, errors.New("exec " + argv[0] + ": ENOENT")
	}
	go func() {
		p.code = f()
		close(p.ended)
	}()
	return p, nil
}

func crash() {
	fmt.Fprintln(os.Stderr, "something broke")
	os.Exit(7)
}

// files answers with the request, then copies its input.
func (g *fakeGuest) files(r *startRequest, f container.FilesRequest, stdin io.Reader, stdout, stderr io.Writer) process {
	p := &filesProcess{ended: make(chan struct{})}
	go func() {
		defer close(p.ended)
		fmt.Fprintf(stdout, "%s %s %s\n", r.ID, f.Op, f.Path)
		if f.Op == container.FilesPut {
			io.Copy(stdout, stdin)
		} else {
			fmt.Fprint(stderr, "ENOENT")
			p.code = 1
		}
	}()
	return p
}

func (g *fakeGuest) signal(sig int)               { g.main.signals <- sig }
func (g *fakeGuest) kill()                        { g.main.signals <- 9 }
func (g *fakeGuest) processes() []kernel.ProcInfo { return []kernel.ProcInfo{{PID: 1, Cmd: "init"}} }
func (g *fakeGuest) stats() Stats                 { return Stats{Used: 1, Limit: 2} }
func (g *fakeGuest) watch(time.Duration)          {}
func (g *fakeGuest) used(a, b int64) *otlp.Used {
	if b-a < 10 {
		return nil
	}
	return &otlp.Used{CPU: b - a}
}
func (g *fakeGuest) ports() (tcp, udp map[uint16]string) {
	return map[uint16]string{80: "127.0.0.1:1234"}, map[uint16]string{53: "127.0.0.1:5353"}
}
func (g *fakeGuest) checkpoint(newID string) (uintptr, error) {
	if newID == "bad" {
		return 0, errors.New("cannot copy")
	}
	return 0, nil
}
func (g *fakeGuest) pause() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.main == nil {
		return errors.New("container is not running")
	}
	return nil
}
func (g *fakeGuest) resume() {}
func (g *fakeGuest) setLimits(l container.Limits) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.main == nil {
		return errors.New("container is not running")
	}
	if l.CpusetCpus == "bad" {
		return errors.New("invalid CPU list")
	}
	return nil
}
func (g *fakeGuest) end(remove bool) {
	if remove || !g.keep {
		os.RemoveAll(g.dir)
	}
}

func launch(t *testing.T) *Shim {
	t.Helper()
	s, err := Launch(t.TempDir(), "c1", false, Label{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func start(t *testing.T, s *Shim, sp container.Spec) *Process {
	t.Helper()
	p, err := s.Start(sp, false)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func waitFor(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(20 * time.Second):
		t.Fatal("timeout waiting for " + what)
	}
}

func result(t *testing.T, p *Process) int {
	t.Helper()
	waitFor(t, "a process", p.Done())
	code, err := p.Result()
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func TestStreams(t *testing.T) {
	s := launch(t)
	// More than the window in both directions.
	in := bytes.Repeat([]byte("0123456789abcdef\n"), 5*window/17)
	var out bytes.Buffer
	sp := spec("cat")
	sp.Stdin, sp.Stdout = bytes.NewReader(in), &out
	if code := result(t, start(t, s, sp)); code != 0 {
		t.Error("exit code", code)
	}
	if !bytes.Equal(in, out.Bytes()) {
		t.Errorf("got %d bytes, want %d", out.Len(), len(in))
	}
	if code := result(t, start(t, s, spec("cat"))); code != 3 {
		t.Error("a process without stdin got one")
	}
}

func TestFiles(t *testing.T) {
	s := launch(t) // and nothing started
	in := bytes.Repeat([]byte("0123456789abcdef"), 5*window/16)
	var out, errs bytes.Buffer
	p, err := s.Files(container.Spec{}, container.FilesRequest{Op: container.FilesPut, Path: "/d"}, bytes.NewReader(in), &out, &errs)
	if err != nil {
		t.Fatal(err)
	}
	if code := result(t, p); code != 0 || out.String() != "c1 put /d\n"+string(in) {
		t.Error(code, out.Len())
	}
	out.Reset()
	p, err = s.Files(container.Spec{}, container.FilesRequest{Op: container.FilesGet, Path: "/x"}, nil, &out, &errs)
	if err != nil {
		t.Fatal(err)
	}
	if code := result(t, p); code != 1 || errs.String() != "ENOENT" {
		t.Error(code, errs.String())
	}
}

func TestOutputOrder(t *testing.T) {
	s := launch(t)
	var out bytes.Buffer
	sp := spec("order")
	sp.Stdout, sp.Stderr = &out, &out
	result(t, start(t, s, sp))
	lines := strings.Fields(out.String())
	if len(lines) != 1000 {
		t.Fatal("lines:", len(lines))
	}
	for i, l := range lines {
		if l != strconv.Itoa(i) {
			t.Fatalf("line %d is %s", i, l)
		}
	}
}

func TestRestart(t *testing.T) {
	s := launch(t)
	for i := 1; i <= 3; i++ {
		if code := result(t, start(t, s, spec("runs"))); code != i {
			t.Errorf("run %d got %d: the container is not the same", i, code)
		}
	}
}

func TestStartError(t *testing.T) {
	s := launch(t)
	if _, err := s.Start(spec("nosuch"), false); err == nil || !strings.Contains(err.Error(), "ENOENT") {
		t.Error("got", err)
	}
	if code := result(t, start(t, s, spec("exit", "42"))); code != 42 {
		t.Error("exit code", code)
	}
}

func TestControl(t *testing.T) {
	s := launch(t)
	p := start(t, s, spec("wait"))
	if ps, err := s.Processes(); err != nil || len(ps) != 1 || ps[0].Cmd != "init" {
		t.Error("top:", ps, err)
	}
	if st, err := s.Stats(); err != nil || st != (Stats{Used: 1, Limit: 2}) {
		t.Error("stats:", st, err)
	}
	if u, err := s.UsedIn([][2]int64{{5, 25}, {5, 6}}); err != nil || len(u) != 2 || *u[0] != (otlp.Used{CPU: 20}) || u[1] != nil {
		t.Error("used:", u, err)
	}
	var out bytes.Buffer
	e, err := s.Exec(container.ExecSpec{Argv: []string{"size"}, Stdout: &out, Stderr: &out})
	if err != nil {
		t.Fatal(err)
	}
	e.Resize(30, 100)
	if code := result(t, e); code != 0 || out.String() != "30 100" {
		t.Error("exec:", code, out.String())
	}
	s.Signal(15)
	if code := result(t, p); code != 143 {
		t.Error("exit code", code)
	}
	p = start(t, s, spec("wait"))
	s.Kill()
	if code := result(t, p); code != 137 {
		t.Error("exit code", code)
	}
}

type stalledWriter struct{ release chan struct{} }

func (w stalledWriter) Write(p []byte) (int, error) {
	<-w.release
	return 0, errors.New("gone")
}

func TestKillGroup(t *testing.T) {
	s := launch(t)
	main := start(t, s, spec("wait"))
	e, err := s.Exec(container.ExecSpec{Argv: []string{"wait"}, Stdout: io.Discard, Stderr: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	e.KillGroup()
	if code := result(t, e); code != 128+9 {
		t.Errorf("exec ended with %d", code)
	}
	e.KillGroup() // too late, ignored
	select {
	case <-main.Ended():
		t.Error("the main process ended too")
	default:
	}
}

// A client that does not read must not stop others, nor the container.
func TestStalledReader(t *testing.T) {
	s := launch(t)
	p := start(t, s, spec("wait"))
	stalled := stalledWriter{make(chan struct{})}
	flood, err := s.Exec(container.ExecSpec{Argv: []string{"flood"}, Stdout: stalled})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	flood.out.mu.Lock()
	queued := 0
	for _, c := range flood.out.chunks {
		queued += len(c.data)
	}
	flood.out.mu.Unlock()
	if queued > window {
		t.Error("queued", queued)
	}
	e, err := s.Exec(container.ExecSpec{Argv: []string{"exit", "5"}})
	if err != nil {
		t.Fatal(err)
	}
	if code := result(t, e); code != 5 {
		t.Error("exit code", code)
	}
	s.Signal(15)
	if code := result(t, p); code != 143 {
		t.Error("exit code", code)
	}
	waitFor(t, "the end of the flood", flood.ended)
	close(stalled.release)
	waitFor(t, "its output", flood.Done())
}

// The program notices that its reader is gone.
func TestReaderGone(t *testing.T) {
	s := launch(t)
	start(t, s, spec("wait"))
	gone := stalledWriter{make(chan struct{})}
	close(gone.release)
	p, err := s.Exec(container.ExecSpec{Argv: []string{"flood"}, Stdout: gone})
	if err != nil {
		t.Fatal(err)
	}
	if code := result(t, p); code != 141 {
		t.Error("exit code", code)
	}
}

// The child can end before or after its reply to Exec. Without a reply there is
// no process to wait for, so Exec itself fails.
func TestChildCrash(t *testing.T) {
	t.Run("before reply", func(t *testing.T) {
		testChildCrash(t, func(s *Shim) {
			_, err := s.Exec(container.ExecSpec{Argv: []string{"crash"}})
			if err == nil || !strings.Contains(err.Error(), "something broke") {
				t.Error("exec: got", err)
			}
		})
	})
	t.Run("after reply", func(t *testing.T) {
		testChildCrash(t, func(s *Shim) {
			p, err := s.Exec(container.ExecSpec{Argv: []string{"crash later"}})
			if err != nil {
				t.Fatal(err)
			}
			p.KillGroup()
			checkCrashed(t, "the additional process", p)
		})
	})
}

func testChildCrash(t *testing.T, crash func(*Shim)) {
	s := launch(t)
	e := start(t, s, spec("wait"))
	crash(s)
	checkCrashed(t, "the main process", e)
	if !s.Dead() {
		t.Error("not dead")
	}
	if _, err := s.Start(spec("exit", "0"), false); err == nil {
		t.Error("started in a dead process")
	}
	if _, err := os.Stat(filepath.Join(s.root, "containers", "c1")); !os.IsNotExist(err) {
		t.Error("files left:", err)
	}
}

func checkCrashed(t *testing.T, what string, p *Process) {
	t.Helper()
	waitFor(t, what, p.Done())
	if code, err := p.Result(); code != crashCode || err == nil || !strings.Contains(err.Error(), "something broke") {
		t.Errorf("%s: got %d, %v", what, code, err)
	}
}

func TestClose(t *testing.T) {
	s := launch(t)
	p := start(t, s, spec("wait"))
	dir := filepath.Join(s.root, "containers", "c1")
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
	s.Close()
	waitFor(t, "the main process", p.Done())
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("files left:", err)
	}
}

// With keep the files outlive the process, however it ends, until the
// container is removed.
func TestKeep(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "containers", "c1")
	exists := func(want bool) {
		t.Helper()
		if _, err := os.Stat(dir); (err == nil) != want {
			t.Error("files exist:", err == nil)
		}
	}
	run := func() *Shim {
		t.Helper()
		s, err := Launch(root, "c1", true, Label{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		start(t, s, spec("wait"))
		return s
	}
	run().Leave()
	exists(true)
	run().Terminate()
	exists(true)
	s := run()
	s.Terminate()
	s.Close()
	exists(false)
	run().Close()
	exists(false)
	run().Leave()
	if err := Remove(root, "c1"); err != nil {
		t.Error(err)
	}
	exists(false)
}

// Containers run at the same time, each in a process of its own.
func TestSeveral(t *testing.T) {
	var ps []*Process
	pids := map[int]bool{}
	for range 4 {
		s := launch(t)
		ps = append(ps, start(t, s, spec("wait")))
		pids[s.PID()] = true
	}
	if len(pids) != 4 {
		t.Error("processes:", pids)
	}
	for _, p := range ps {
		select {
		case <-p.Done():
			t.Error("ended early")
		default:
		}
	}
	for i, p := range ps {
		p.s.Signal(i + 1)
		if code := result(t, p); code != 129+i {
			t.Error("exit code", code)
		}
	}
}

func TestServerDies(t *testing.T) {
	root := t.TempDir()
	cmd := exec.Command(os.Args[0], root)
	cmd.Env = append(os.Environ(), roleEnv+"=server")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var pid uint32
	_, scanErr := fmt.Fscan(stdout, &pid)
	var waitChild func(time.Duration) error
	if scanErr == nil {
		waitChild, err = watchProcess(pid)
	}
	cmd.Process.Kill() // no chance to clean up
	cmd.Wait()
	if scanErr != nil || err != nil {
		t.Fatal("server:", scanErr, err)
	}
	if err := waitChild(20 * time.Second); err != nil {
		t.Fatal("the child outlives the server:", err)
	}
	if _, err := os.Stat(filepath.Join(root, "containers", "c1")); !os.IsNotExist(err) {
		t.Error("files left:", err)
	}
}

type limitedWriter struct{ left int }

func (w *limitedWriter) Write(p []byte) (int, error) {
	if w.left -= len(p); w.left < 0 {
		return 0, errors.New("enough")
	}
	return len(p), nil
}

func TestCheckpointAndPorts(t *testing.T) {
	s := launch(t)
	if _, err := s.Start(spec("wait"), false); err != nil {
		t.Fatal(err)
	}
	if m, u, err := s.Ports(); err != nil || m[80] != "127.0.0.1:1234" || u[53] != "127.0.0.1:5353" {
		t.Errorf("ports: %v, %v, %v", m, u, err)
	}
	if _, err := s.Checkpoint("c2"); err != nil {
		t.Error(err)
	}
	if _, err := s.Checkpoint("bad"); err == nil || err.Error() != "cannot copy" {
		t.Errorf("error: %v", err)
	}
}

func TestPauseMessages(t *testing.T) {
	s := launch(t)
	if err := s.Pause(); err == nil || err.Error() != "container is not running" {
		t.Errorf("pause before start: %v", err)
	}
	if _, err := s.Start(spec("wait"), false); err != nil {
		t.Fatal(err)
	}
	if err := s.Pause(); err != nil {
		t.Error("pause:", err)
	}
	if err := s.Resume(); err != nil {
		t.Error("resume:", err)
	}
}

func TestLimitsMessages(t *testing.T) {
	s := launch(t)
	if err := s.SetLimits(container.Limits{PidsLimit: 5}); err == nil || err.Error() != "container is not running" {
		t.Errorf("limits before start: %v", err)
	}
	if _, err := s.Start(spec("wait"), false); err != nil {
		t.Fatal(err)
	}
	want := container.Limits{CPUQuota: 50000, CPUPeriod: 100000, CpusetCpus: "0", PidsLimit: 5}
	if err := s.SetLimits(want); err != nil {
		t.Error("limits:", err)
	}
	if err := s.SetLimits(container.Limits{CpusetCpus: "bad"}); err == nil || err.Error() != "invalid CPU list" {
		t.Errorf("bad limits: %v", err)
	}
}

// A thread that waits for a slow reader could not stop for a checkpoint.
func TestSenderFree(t *testing.T) {
	s := newSender(&conn{w: io.Discard}, 1)
	done := make(chan struct{})
	go func() {
		s.write(1, make([]byte, 2*window))
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("the write did not wait")
	case <-time.After(50 * time.Millisecond):
	}
	s.setFree(true)
	<-done
	s.setFree(false)
	s.ack(2 * window) // it was sent, so it is acknowledged
	if s.credit != window {
		t.Errorf("credit %d", s.credit)
	}
}

func BenchmarkOutput(b *testing.B) {
	s, err := Launch(b.TempDir(), "c1", false, Label{})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	const size = 100 << 20
	b.SetBytes(size)
	for b.Loop() {
		sp := spec("flood")
		sp.Stdout = &limitedWriter{size}
		p, err := s.Start(sp, false)
		if err != nil {
			b.Fatal(err)
		}
		<-p.Done()
	}
}
