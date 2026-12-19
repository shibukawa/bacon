package api

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/shim"
	"github.com/shibukawa/bacon/internal/whptest"
)

const roleEnv = "BACON_API_TEST_ROLE"

// TestMain also runs as the process of a container (package shim), for the
// tests that run real containers.
func TestMain(m *testing.M) {
	if os.Getenv(roleEnv) == "shim" {
		os.Exit(shim.Serve())
	}
	os.Setenv(roleEnv, "shim")
	shim.Command = []string{os.Args[0]}
	os.Exit(m.Run())
}

// realServer returns a daemon with an image "keepfs:test" that has the
// program testdata/keepfs.
func realServer(t *testing.T) *Server {
	t.Helper()
	whptest.Need(t)
	exe := filepath.Join(t.TempDir(), "keepfs")
	cmd := exec.Command("go", "build", "-o", exe, ".")
	cmd.Dir = filepath.Join("..", "..", "testdata", "keepfs")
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
	diff, _, err := store.AddLayer(func(w io.Writer) error {
		tw := tar.NewWriter(w)
		tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "etc/", Mode: 0o755})
		tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "tmp/", Mode: 0o1777})
		tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "gone", Mode: 0o644})
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "keepfs", Mode: 0o755, Size: int64(len(bin))}); err != nil {
			return err
		}
		tw.Write(bin)
		return tw.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"architecture":"` + image.Arch + `","os":"linux","config":{"Env":["PATH=/"],"Cmd":["/keepfs","list"]},"rootfs":{"type":"layers","diff_ids":["` + diff + `"]},"history":[{"created_by":"test"}]}`)
	im := &image.Image{ID: image.Digest(raw), Digest: image.Digest(raw), RawConfig: raw, Names: []string{image.NormalizeName("keepfs:test")}}
	json.Unmarshal(raw, &im.Config)
	if err := store.Save(im); err != nil {
		t.Fatal(err)
	}
	d, err := NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(d)
	t.Cleanup(func() {
		for _, c := range d.list() {
			d.Remove(c, true)
		}
		d.Close()
	})
	return s
}

// raw sends a request and returns the status and body.
func raw(s *Server, method, path string, body io.Reader) (int, []byte) {
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(method, "http://localhost/v1.47"+path, body))
	return w.Code, w.Body.Bytes()
}

func createCtr(t *testing.T, s *Server, img string, cmd ...string) string {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"Image": img, "Cmd": cmd})
	return call(t, s, "POST", "/containers/create", string(b), 201)["Id"].(string)
}

func tarNames(t *testing.T, b []byte) []string {
	t.Helper()
	var out []string
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, h.Name)
	}
}

// TestRealPauseCommit pauses a container and makes images of it with docker
// commit and docker export, then docker import.
func TestRealPauseCommit(t *testing.T) {
	s := realServer(t)
	id := createCtr(t, s, "keepfs:test", "/keepfs", "wait", "/tmp/created")
	call(t, s, "POST", "/containers/"+id+"/start", "", 204)
	var changes []map[string]any
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		_, b := raw(s, "GET", "/containers/"+id+"/changes", nil)
		changes = nil
		json.Unmarshal(b, &changes)
		if slices.ContainsFunc(changes, func(c map[string]any) bool { return c["Path"] == "/tmp/created" }) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no /tmp/created in %s", b)
		}
	}
	want := []map[string]any{{"Path": "/tmp", "Kind": 0.0}, {"Path": "/tmp/created", "Kind": 1.0}}
	if b, _ := json.Marshal(changes); string(b) != mustJSON(want) {
		t.Errorf("changes: %s, want %s", b, mustJSON(want))
	}

	// Pause.
	call(t, s, "POST", "/containers/"+id+"/pause", "", 204)
	call(t, s, "POST", "/containers/"+id+"/pause", "", 409)
	st := call(t, s, "GET", "/containers/"+id+"/json", "", 200)["State"].(map[string]any)
	if st["Status"] != "paused" || st["Paused"] != true || st["Running"] != true {
		t.Errorf("state while paused: %v", st)
	}
	ps := call(t, s, "GET", "/containers/json?filters="+url.QueryEscape(`{"status":["paused"]}`), "", 200)["list"].([]any)
	if len(ps) != 1 || !strings.HasSuffix(ps[0].(map[string]any)["Status"].(string), "(Paused)") {
		t.Errorf("docker ps: %v", ps)
	}
	call(t, s, "POST", "/containers/"+id+"/exec", `{"Cmd":["/keepfs","list"]}`, 409)
	if n := call(t, s, "GET", "/info", "", 200)["ContainersPaused"]; n != 1.0 {
		t.Errorf("ContainersPaused %v", n)
	}
	call(t, s, "POST", "/containers/"+id+"/unpause", "", 204)
	call(t, s, "POST", "/containers/"+id+"/unpause", "", 409)
	call(t, s, "POST", "/containers/"+id+"/exec", `{"Cmd":["/keepfs","list"]}`, 201)

	// Commit, which pauses the container meanwhile.
	q := url.Values{"container": {id}, "repo": {"committed"}, "tag": {"v1"}, "comment": {"a comment"}, "author": {"me"},
		"changes": {"ENV A=1 B=$PATH", `CMD ["/keepfs", "list"]`, "WORKDIR /tmp", "EXPOSE 80"}}
	img := call(t, s, "POST", "/commit?"+q.Encode(), "", 201)["Id"].(string)
	call(t, s, "POST", "/commit?container="+id+"&changes=RUN+true", "", 400)
	in := call(t, s, "GET", "/images/committed:v1/json", "", 200)
	cfg := in["Config"].(map[string]any)
	if in["Id"] != img || in["Comment"] != "a comment" || in["Author"] != "me" ||
		mustJSON(cfg["Env"]) != `["A=1","B=/","PATH=/"]` || mustJSON(cfg["Cmd"]) != `["/keepfs","list"]` ||
		cfg["WorkingDir"] != "/tmp" || mustJSON(cfg["ExposedPorts"]) != `{"80/tcp":{}}` {
		t.Errorf("committed image: %v", in)
	}
	if l := in["RootFS"].(map[string]any)["Layers"].([]any); len(l) != 2 {
		t.Errorf("layers: %v", l)
	}
	if st := call(t, s, "GET", "/containers/"+id+"/json", "", 200)["State"].(map[string]any); st["Status"] != "running" {
		t.Errorf("after commit: %v", st)
	}
	// The new image has the file.
	c2 := createCtr(t, s, "committed:v1", "/keepfs", "list")
	call(t, s, "HEAD", "/containers/"+c2+"/archive?path=/tmp/created", "", 200)
	if b, _ := json.Marshal(call(t, s, "GET", "/containers/"+c2+"/changes", "", 200)["list"]); string(b) != "[]" {
		t.Errorf("changes of a new container: %s", b)
	}

	// Export and import.
	code, tb := raw(s, "GET", "/containers/"+id+"/export", nil)
	if names := tarNames(t, tb); code != 200 || !slices.Contains(names, "tmp/created") || !slices.Contains(names, "keepfs") {
		t.Fatalf("export: %d %v", code, names)
	}
	code, b := raw(s, "POST", "/images/create?fromSrc=-&repo=imported&message=hello&changes="+url.QueryEscape(`CMD ["/keepfs"]`), bytes.NewReader(tb))
	if code != 200 || !strings.Contains(string(b), `"status":"sha256:`) {
		t.Fatalf("import: %d %s", code, b)
	}
	in = call(t, s, "GET", "/images/imported/json", "", 200)
	if mustJSON(in["Config"].(map[string]any)["Cmd"]) != `["/keepfs"]` || len(in["RootFS"].(map[string]any)["Layers"].([]any)) != 1 {
		t.Errorf("imported image: %v", in)
	}
	c3 := createCtr(t, s, "imported", "/keepfs", "list")
	call(t, s, "HEAD", "/containers/"+c3+"/archive?path=/tmp/created", "", 200)
	if code, b := raw(s, "POST", "/images/create?fromSrc=-&repo=bad", strings.NewReader("not a tar")); code != 200 || !strings.Contains(string(b), "error") {
		t.Errorf("import of garbage: %d %s", code, b)
	}

	// A paused container ends with SIGKILL, as in Docker.
	call(t, s, "POST", "/containers/"+id+"/pause", "", 204)
	call(t, s, "POST", "/containers/"+id+"/kill", "", 204)
	if code := call(t, s, "POST", "/containers/"+id+"/wait", "", 200)["StatusCode"]; code != 137.0 {
		t.Errorf("exit code %v", code)
	}
	call(t, s, "POST", "/containers/"+id+"/pause", "", 409)
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
