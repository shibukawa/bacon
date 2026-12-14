package monitor

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/httptap"
	"github.com/shibukawa/bacon/internal/image"
)

const convertEnv = "BACON_TEST_CONVERT"

func TestMain(m *testing.M) {
	if os.Getenv(convertEnv) != "" { // started by Server.convert
		os.Exit(Convert(os.Args[2:]))
	}
	os.Exit(m.Run())
}

func put(t *testing.T, s *filestore, container string, id uint64, at int64, name, kind, body string) string {
	t.Helper()
	by := origin{ID: container, Name: "web"}
	os.MkdirAll(s.dirOf(container), 0o700)
	if err := httptap.Write(filepath.Join(s.dirOf(container), httptap.Name(id)), []byte(body)); err != nil {
		t.Fatal(err)
	}
	s.add(by, httptap.File{ID: id, At: at, Name: name, Kind: kind, Method: "PUT", Path: "/" + name, Size: int64(len(body)), Upload: true,
		Trace: "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"})
	return fileKey(container, id)
}

func TestFiles(t *testing.T) {
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, err := api.NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := New(d)
	s.convertEnv = []string{convertEnv + "=1"}
	get := func(method, path string) (int, string) {
		r := httptest.NewRequest(method, "http://localhost"+path, nil)
		r.Header.Set("Authorization", "Bearer "+s.Token)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if typ := w.Header().Get("Content-Type"); strings.HasPrefix(path, "/api/files/") && w.Code == 200 && typ != "application/octet-stream" {
			t.Errorf("%s has the type %q", path, typ)
		}
		return w.Code, w.Body.String()
	}
	if code, _ := get("GET", "/api/files"); code != 503 {
		t.Errorf("without a directory: %d", code)
	}
	if err := s.KeepFiles(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const a, b = "aaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbb"
	html := put(t, &s.files, a, 1, 100, "x.html", "html", "<script>")
	csv := put(t, &s.files, a, 2, 200, "x.csv", "csv", "a,b\n1,2\n")
	bad := put(t, &s.files, b, 3, 300, "x.docx", "word", "nothing")

	if _, body := get("GET", "/api/files"); strings.Index(body, bad) > strings.Index(body, csv) || !strings.Contains(body, html) || strings.Contains(body, "0123456789abcdef") {
		t.Error(body) // the newest first, and no link to an unknown trace
	}
	if _, body := get("GET", "/api/files?q=X.CSV"); !strings.Contains(body, csv) || strings.Contains(body, html) || !strings.Contains(body, `"Total":3`) {
		t.Error(body)
	}
	if code, body := get("GET", "/api/files/"+html); code != 200 || body != "<script>" {
		t.Error(code, body)
	}
	for range 2 { // the second time it is there already
		if code, body := get("GET", "/api/files/"+csv+"/bdf"); code != 200 || len(body) < 100 {
			t.Error(code, body)
		}
	}
	for path, want := range map[string]int{bad + "/bdf": 422, html + "/bdf": 422, a + "-9": 404, "..%2Flock": 404} {
		if code, body := get("GET", "/api/files/"+path); code != want {
			t.Error(path, code, body)
		}
	}
	if l, _ := filepath.Glob(filepath.Join(s.files.dir, "*", "*.new")); len(l) > 0 {
		t.Error(l)
	}

	// The log of a starts after the first file, and b is gone.
	s.files.expire(func(id string) (int64, bool) { return 150, id == a })
	if s.files.find(html) != nil || s.files.find(csv) == nil || s.files.find(bad) != nil || s.files.bytes != 8 {
		t.Errorf("%+v", s.files.files)
	}
	if _, err := os.Stat(s.files.dirOf(b)); err == nil {
		t.Error("the files of a removed container are still there")
	}
	if l, _ := os.ReadDir(s.files.dirOf(a)); len(l) != 2 {
		t.Error(l)
	}
	os.WriteFile(filepath.Join(s.files.dirOf(a), "77"), nil, 0o600)
	s.files.tidy(time.Hour)
	if l, _ := os.ReadDir(s.files.dirOf(a)); len(l) != 3 {
		t.Error(l)
	}
	s.files.tidy(-time.Hour)
	if l, _ := os.ReadDir(s.files.dirOf(a)); len(l) != 2 {
		t.Error(l)
	}
	for i := range uint64(keptFiles + 5) {
		s.files.add(origin{ID: a}, httptap.File{ID: 100 + i, At: 500})
	}
	s.files.expire(func(string) (int64, bool) { return 0, true })
	if n := len(s.files.files); n != keptFiles || s.files.find(csv) != nil {
		t.Errorf("%d files", n)
	}
	if code, _ := get("DELETE", "/api/files"); code != 200 || len(s.files.files) != 0 {
		t.Error(code, len(s.files.files))
	}
}

func TestLeftDirectories(t *testing.T) {
	temp := t.TempDir()
	var running, next filestore
	if err := running.open(temp); err != nil {
		t.Fatal(err)
	}
	defer running.close()
	old := filepath.Join(temp, tempPrefix+"1")
	os.MkdirAll(filepath.Join(old, "sub"), 0o700)
	os.WriteFile(filepath.Join(old, "lock"), nil, 0o600)
	os.WriteFile(filepath.Join(old, "sub", "1"), nil, 0o600)
	if err := next.open(temp); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); err == nil {
		t.Error("the directory of an earlier server is still there")
	}
	if _, err := os.Stat(running.dir); err != nil {
		t.Error("the directory of a running server is gone")
	}
	next.close()
	if _, err := os.Stat(next.dir); err == nil {
		t.Error("the directory is still there after the end")
	}
}
