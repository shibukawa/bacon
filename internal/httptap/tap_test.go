package httptap

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// tapped is a server behind a Store: what goes over its connections is cut in
// random pieces and followed, as the kernel does it.
type tapped struct {
	*httptest.Server
	s        *Store
	found    chan File
	requests chan File // of Kind KindRequest
}

type tapListener struct {
	net.Listener
	s *Store
}

type tapConn struct {
	net.Conn
	s    *Store
	once sync.Once
	mu   sync.Mutex
	c    *Conn
}

func (l tapListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &tapConn{Conn: c, s: l.s}, nil
}

func (c *tapConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b[:min(len(b), 1+rand.Intn(5000))])
	c.mu.Lock()
	defer c.mu.Unlock()
	if n > 0 {
		c.once.Do(func() { c.c = c.s.Follow(netip.MustParseAddr("10.0.0.9")) })
		if c.c != nil && !c.c.Received(b[:n]) {
			c.c = nil
		}
	}
	if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) && c.c != nil { // net/http stops reading with a deadline
		c.c.EndReceived()
	}
	return n, err
}

func (c *tapConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	if c.c != nil && !c.c.Sent(b) {
		c.c = nil
	}
	c.mu.Unlock()
	return c.Conn.Write(b)
}

func (c *tapConn) Close() error {
	c.mu.Lock()
	if c.c != nil {
		c.c.EndReceived()
		c.c.EndSent()
	}
	c.mu.Unlock()
	return c.Conn.Close()
}

func serve(t *testing.T, h http.HandlerFunc) *tapped {
	x := &tapped{s: &Store{}, found: make(chan File, 1000), requests: make(chan File, 1000)}
	x.s.Found = func(f File) {
		if f.Kind == KindRequest {
			x.requests <- f
		} else {
			x.found <- f
		}
	}
	x.s.Keep(t.TempDir(), true)
	x.Server = httptest.NewUnstartedServer(h)
	x.Listener = tapListener{x.Listener, x.s}
	x.Start()
	t.Cleanup(x.Close)
	return x
}

func (x *tapped) next(t *testing.T) (File, string) {
	t.Helper()
	select {
	case f := <-x.found:
		b, _ := x.s.Content(f.ID)
		return f, string(b)
	case <-time.After(10 * time.Second):
		t.Fatal("no file was found")
		panic("")
	}
}

func form(files map[string]string) (io.Reader, string) {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	w.WriteField("title", "a field")
	for name, body := range files {
		p, _ := w.CreateFormFile("file", name)
		io.WriteString(p, body)
	}
	w.Close()
	return &b, w.FormDataContentType()
}

func TestFiles(t *testing.T) {
	var z bytes.Buffer
	zw := gzip.NewWriter(&z)
	zw.Write([]byte("a,b\n1,2\n"))
	zw.Close()
	x := serve(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		h := w.Header()
		switch r.URL.Path {
		case "/report":
			h.Set("Content-Type", "application/pdf")
			h.Set("Content-Disposition", `attachment; filename*=UTF-8''%E5%A0%B1%E5%91%8A.pdf`)
			io.WriteString(w, "%PDF")
		case "/data.csv":
			h.Set("Content-Type", "text/csv; charset=utf-8")
			h.Set("Content-Encoding", "gzip")
			w.Write(z.Bytes())
		case "/api":
			h.Set("Content-Type", "application/json")
			io.WriteString(w, `{"a":1}`)
		case "/missing.pdf":
			w.WriteHeader(404)
			io.WriteString(w, "no")
		case "/br.css":
			h.Set("Content-Type", "text/css")
			h.Set("Content-Encoding", "br")
			io.WriteString(w, "???")
		case "/up":
			w.WriteHeader(201)
		}
	})
	do := func(method, path string, body io.Reader, head ...string) {
		q, _ := http.NewRequest(method, x.URL+path, body)
		for i := 0; i < len(head); i += 2 {
			q.Header.Set(head[i], head[i+1])
		}
		res, err := http.DefaultTransport.RoundTrip(q)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}
	none := func(what string) {
		t.Helper()
		time.Sleep(20 * time.Millisecond)
		if len(x.found) > 0 {
			t.Errorf("%s: found %+v", what, <-x.found)
		}
	}

	do("GET", "/report?secret=1", nil, "traceparent", "00-trace-span-01")
	f, body := x.next(t)
	if f.Name != "報告.pdf" || f.Kind != "pdf" || f.Upload || f.Path != "/report" || f.Trace != "00-trace-span-01" || f.From != "10.0.0.9" || f.Status != 200 || f.Size != 4 || body != "%PDF" {
		t.Errorf("%+v %q", f, body)
	}
	do("GET", "/data.csv", nil, "Accept-Encoding", "gzip")
	if f, body := x.next(t); f.Name != "data.csv" || f.Kind != "csv" || f.Size != 8 || body != "a,b\n1,2\n" {
		t.Errorf("%+v %q", f, body)
	}
	do("GET", "/br.css", nil)
	if f, _ := x.next(t); f.Kind != "css" || f.Why != "encoded" {
		t.Errorf("%+v", f)
	}
	do("GET", "/api", nil)
	do("GET", "/missing.pdf", nil)
	do("HEAD", "/data.csv", nil)
	do("POST", "/api2", strings.NewReader(`{"x":2}`), "Content-Type", "application/json")
	do("POST", "/api2", strings.NewReader(`x=2`), "Content-Type", "application/x-www-form-urlencoded")
	none("not files")

	b, typ := form(map[string]string{`C:\docs\x.docx`: strings.Repeat("w", 70000)})
	do("POST", "/up", b, "Content-Type", typ)
	if f, body := x.next(t); f.Name != "x.docx" || f.Kind != "word" || !f.Upload || f.Status != 201 || len(body) != 70000 {
		t.Errorf("%+v %d", f, len(body))
	}
	do("PUT", "/up", strings.NewReader("raw"), "Content-Type", "application/octet-stream")
	if f, body := x.next(t); f.Name != "" || f.Kind != "other" || !f.Upload || body != "raw" {
		t.Errorf("%+v %q", f, body)
	}
	do("PUT", "/bucket/t.parquet", strings.NewReader("3;chunk-signature=ab\r\nPAR\r\n1;chunk-signature=cd\r\n1\r\n0;chunk-signature=ef\r\n\r\n"), "Content-Encoding", "aws-chunked")
	if f, body := x.next(t); f.Name != "t.parquet" || f.Kind != "parquet" || body != "PAR1" {
		t.Errorf("%+v %q", f, body)
	}
}

// TestManyFiles sends files at the same time over several connections.
func TestManyFiles(t *testing.T) {
	x := serve(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/csv")
		w.Write(b)
	})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := range 25 {
				res, err := http.Post(fmt.Sprintf("%s/%d-%d.csv", x.URL, i, k), "text/csv", strings.NewReader(strings.Repeat(fmt.Sprintf("%d,%d\n", i, k), 1+i*k*100)))
				if err != nil {
					t.Error(err)
					return
				}
				io.Copy(io.Discard, res.Body)
				res.Body.Close()
			}
		}()
	}
	wg.Wait()
	up := 0
	for range 400 {
		f, body := x.next(t)
		var i, k int
		fmt.Sscanf(f.Path, "/%d-%d.csv", &i, &k)
		if body != strings.Repeat(fmt.Sprintf("%d,%d\n", i, k), 1+i*k*100) {
			t.Fatalf("%+v: %d bytes", f, len(body))
		}
		if f.Upload {
			up++
		}
	}
	if up != 200 {
		t.Errorf("%d uploads", up)
	}
}

func TestNotHTTP(t *testing.T) {
	s := &Store{Found: func(f File) {
		if f.Kind != KindRequest {
			t.Errorf("%+v", f)
		}
	}}
	if s.Follow(netip.Addr{}) != nil {
		t.Error("followed, but nobody wants files")
	}
	s.Keep(t.TempDir(), true)
	c := s.Follow(netip.Addr{})
	c.Received([]byte("GET me a coffee\r\n\r\n"))
	for i := 0; c.Received([]byte("x")); i++ {
		if time.Sleep(time.Millisecond); i > 5000 {
			t.Fatal("still followed")
		}
	}
	c = s.Follow(netip.Addr{})
	c.Received([]byte("GET /ws.pdf HTTP/1.1\r\nUpgrade: websocket\r\n\r\n"))
	c.Sent([]byte("HTTP/1.1 101 Switching Protocols\r\n\r\n"))
	for i := 0; c.Sent([]byte("x")); i++ {
		if time.Sleep(time.Millisecond); i > 5000 {
			t.Fatal("still followed after an upgrade")
		}
	}
	// A reader that does not come along ends it, and nobody waits.
	q := newQueue(&s.held)
	n := 0
	for q.add(make([]byte, 1<<20)) {
		n++
	}
	if n != maxQueue>>20 {
		t.Errorf("%d MB in the queue", n)
	}
	// A file that does not arrive completely is listed, without its content.
	found := make(chan File, 1)
	s.Found = func(f File) {
		if f.Kind != KindRequest {
			found <- f
		}
	}
	c = s.Follow(netip.Addr{})
	c.Received([]byte("GET /x.pdf HTTP/1.1\r\n\r\n"))
	c.Sent([]byte("HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nabc"))
	c.EndSent()
	if f := <-found; f.Why != "broken" || f.Size != 3 {
		t.Errorf("%+v", f)
	}
}

func TestStore(t *testing.T) {
	dir := t.TempDir()
	var last File
	s := &Store{Found: func(f File) { last = f }}
	s.Keep(dir, true)
	s.add(&File{Name: "a", body: []byte("a")})
	a := last.ID
	s.add(&File{Name: "b", body: make([]byte, memoryBytes)}) // too much together
	b := last.ID
	for i := 0; ; i++ {
		if got, err := os.ReadFile(filepath.Join(dir, Name(a))); err == nil && string(got) == "a" {
			break
		} else if i > 500 {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.writing.Lock() // it is done
	s.writing.Unlock()
	if _, ok := s.Content(a); ok {
		t.Error("the first file is still in memory")
	}
	if _, ok := s.Content(b); !ok {
		t.Error("the second file is not in memory")
	}
	s.write(0)
	if st, err := os.Stat(filepath.Join(dir, Name(b))); err != nil || st.Size() != memoryBytes || s.bytes != 0 || len(s.files) != 0 {
		t.Error(st, err, s.bytes)
	}
	s.add(&File{Name: "c", body: []byte("c")})
	s.Forget()
	if _, ok := s.Content(last.ID); ok || s.bytes != 0 {
		t.Error("not forgotten")
	}
	if l, _ := filepath.Glob(filepath.Join(dir, "new-*")); len(l) > 0 {
		t.Error(l)
	}
}

// TestFlood sends files faster than they can be written.
func TestFlood(t *testing.T) {
	x := serve(t, func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body) })
	var found atomic.Int64
	x.s.Found = func(f File) {
		if f.Kind != KindRequest {
			found.Add(1)
		}
	}
	var most atomic.Int64
	body := strings.Repeat("1,2,3\n", 170000)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				q, _ := http.NewRequest("PUT", x.URL+"/x.csv", strings.NewReader(body))
				res, err := http.DefaultClient.Do(q)
				if err != nil {
					t.Error(err)
					return
				}
				res.Body.Close()
				most.Store(max(most.Load(), x.s.held.Load()))
			}
		}()
	}
	wg.Wait()
	if found.Load() == 0 || most.Load() > maxHeld+maxHeld/4 {
		t.Errorf("%d files, %d MB in memory", found.Load(), most.Load()>>20)
	}
	for i := 0; ; i++ { // all that is left is in the list
		x.s.writing.Lock()
		x.s.mu.Lock()
		left := x.s.held.Load() - x.s.bytes
		x.s.mu.Unlock()
		x.s.writing.Unlock()
		if left == 0 {
			break
		}
		if i > 1000 {
			t.Fatalf("%d bytes are lost", left)
		}
		time.Sleep(10 * time.Millisecond)
	}
	x.s.Forget()
	x.s.writing.Lock() // nothing uses the directory now
	x.s.writing.Unlock()
	if n := x.s.held.Load(); n != 0 {
		t.Errorf("%d bytes are held", n)
	}
}

func TestRequests(t *testing.T) {
	x := serve(t, func(w http.ResponseWriter, r *http.Request) {
		r.ParseMultipartForm(1 << 20)
		w.Header().Set("X-Answer", "yes")
		if r.URL.Path == "/report.pdf" {
			w.Header().Set("Content-Type", "application/pdf")
			io.WriteString(w, "%PDF-1.7")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true}`)
	})
	got := func() File {
		t.Helper()
		select {
		case f := <-x.requests:
			return f
		case <-time.After(10 * time.Second):
			t.Fatal("no request was found")
			panic("")
		}
	}
	// A call without a file: only the request.
	q, _ := http.NewRequest("POST", x.URL+"/api/items/42?sort=new&page=2", strings.NewReader(`{"name":"x"}`))
	q.Header.Set("Content-Type", "application/json")
	q.Header.Set("Traceparent", "00-"+strings.Repeat("a", 32)+"-"+strings.Repeat("b", 16)+"-01")
	if _, err := http.DefaultClient.Do(q); err != nil {
		t.Fatal(err)
	}
	r := got()
	if r.Method != "POST" || r.Path != "/api/items/42" || r.Query != "sort=new&page=2" || r.Status != 200 || r.Trace == "" ||
		r.Body != `{"name":"x"}` || r.BodySize != 12 || r.AnswerBody != `{"ok":true}` || r.AnswerSize != 11 ||
		r.Header["Content-Type"][0] != "application/json" || r.AnswerHeader["X-Answer"][0] != "yes" || r.Header["Host"] == nil || r.Ms < 0 { // 0 where the clock is coarse
		t.Errorf("%+v", r)
	}
	// A form with a file and a field: the file names its request.
	body, typ := form(map[string]string{"a.csv": "1,2"})
	q, _ = http.NewRequest("POST", x.URL+"/upload", body)
	q.Header.Set("Content-Type", typ)
	if _, err := http.DefaultClient.Do(q); err != nil {
		t.Fatal(err)
	}
	r = got()
	f, _ := x.next(t)
	if f.Exchange != r.ID || f.Header != nil || r.Body != "" && !strings.Contains(r.Body, "1,2") {
		t.Errorf("file %+v of %+v", f, r)
	}
	// An answer that is not text has no preview, and the file names its request.
	res, err := http.Get(x.URL + "/report.pdf")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	r = got()
	if f, _ = x.next(t); f.Exchange != r.ID || f.Kind != "pdf" || r.AnswerSize != 8 {
		t.Errorf("file %+v of %+v", f, r)
	}
}

func TestPreview(t *testing.T) {
	long := strings.Repeat("é", maxPreview) // 2 bytes each
	for _, c := range []struct {
		in, encoding, want string
	}{
		{"hello", "", "hello"},
		{"a\x00b", "", ""},
		{"\xff\xfe", "", ""},
		{long, "", strings.Repeat("é", maxPreview/2) + "…"},
		{"a" + long, "", "a" + strings.Repeat("é", maxPreview/2-1) + "…"},
		{"", "", ""},
	} {
		p := &peek{r: strings.NewReader(c.in)}
		io.Copy(io.Discard, p)
		if got := p.text(c.encoding); got != c.want {
			t.Errorf("%.20q: %.20q, want %.20q", c.in, got, c.want)
		}
		if p.size != int64(len(c.in)) {
			t.Errorf("%.20q: size %d", c.in, p.size)
		}
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	io.WriteString(w, "zipped")
	w.Close()
	p := &peek{r: bytes.NewReader(gz.Bytes())}
	io.Copy(io.Discard, p)
	if got := p.text("gzip"); got != "zipped" {
		t.Errorf("gzip: %q", got)
	}
}

func TestRequestsOnly(t *testing.T) {
	x := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		io.WriteString(w, "%PDF-1.7")
	})
	x.s.Keep(t.TempDir(), false)
	body, typ := form(map[string]string{"a.csv": "1,2"})
	if _, err := http.Post(x.URL+"/up", typ, body); err != nil {
		t.Fatal(err)
	}
	if _, err := http.Get(x.URL + "/report.pdf"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case r := <-x.requests:
			if r.Status != 200 {
				t.Errorf("%+v", r)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no request was found")
		}
	}
	select {
	case f := <-x.found:
		t.Errorf("a file without files: %+v", f)
	case <-time.After(100 * time.Millisecond):
	}
}
