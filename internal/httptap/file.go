package httptap

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httputil"
	"path"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// File is what is known of a file that was sent in a request (Upload) or in a
// response.
type File struct {
	ID     uint64
	At     int64 // Unix ms: of the request
	Upload bool  `json:",omitempty"`
	Method string
	Path   string // without the query
	Status int    `json:",omitempty"` // 0: there was no answer
	From   string // address of the client
	Trace  string `json:",omitempty"` // the header traceparent

	// Exchange is the ID of the File of Kind KindRequest that a file came
	// with.
	Exchange uint64 `json:",omitempty"`

	// Only of a File of Kind KindRequest, which is the request itself and
	// its answer: the query, the headers, the fields of a form that are not
	// files, and the start of the bodies if they are text. Long ones are cut.
	Query        string              `json:",omitempty"`
	Header       map[string][]string `json:",omitempty"`
	AnswerHeader map[string][]string `json:",omitempty"`
	Fields       []Field             `json:",omitempty"`
	Body         string              `json:",omitempty"`
	AnswerBody   string              `json:",omitempty"`
	BodySize     int64               `json:",omitempty"` // as it was sent
	AnswerSize   int64               `json:",omitempty"`
	Ms           float64             `json:",omitempty"` // until the answer ended

	Name string // may be empty
	Type string // media type
	Kind string // see kinds
	Size int64
	Why  string `json:",omitempty"` // why the content is missing

	body []byte // nil: see Why
	kept time.Time
}

// Field is a field of a form.
type Field struct{ Name, Value string }

// KindRequest is the Kind of the File that is a request and its answer.
const KindRequest = "request"

const (
	maxFile  = 100 << 20
	maxParts = 100 // files in a request
	maxText  = 300 // bytes of a name or path

	maxValue   = 2 << 10  // bytes of a value of a header or field, or of a query
	maxHeaders = 16 << 10 // bytes of the headers of a request or answer, or of its fields
	maxPreview = 16 << 10 // bytes of a body that are kept as text
)

// peek passes on a body and keeps its start.
type peek struct {
	r    io.Reader
	head []byte
	size int64
}

func (p *peek) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if left := maxPreview + 1 - len(p.head); left > 0 {
		p.head = append(p.head, b[:min(n, left)]...)
	}
	p.size += int64(n)
	return n, err
}

func (p *peek) Close() error { return nil }

// text returns the start of the body as text, decoded, or "" if it is not
// text or not all of it is there for a compression.
func (p *peek) text(encodings string) string {
	b := p.head
	if e := strings.ToLower(strings.TrimSpace(encodings)); e != "" && e != "identity" {
		if len(b) > maxPreview || strings.Contains(e, ",") {
			return ""
		}
		var err error
		if b, err = decode(b, e); err != nil {
			return ""
		}
	}
	cut := len(b) > maxPreview
	b = b[:min(len(b), maxPreview)]
	if cut { // the last character may be cut
		for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
			if utf8.RuneStart(b[i]) {
				if !utf8.FullRune(b[i:]) {
					b = b[:i]
				}
				break
			}
		}
	}
	if !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
		return ""
	}
	if cut {
		return string(b) + "…"
	}
	return string(b)
}

// cut returns s, or its start and "…" if it has more than n bytes.
func cut(s string, n int) string {
	s = strings.ToValidUTF8(s, "�")
	if len(s) <= n {
		return s
	}
	for !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// headers returns a copy of h of up to maxHeaders bytes.
func headers(h http.Header) map[string][]string {
	out, n := map[string][]string{}, 0
	for k, vs := range h {
		for _, v := range vs {
			if n += len(k) + len(v); n > maxHeaders {
				return out
			}
			out[k] = append(out[k], cut(v, maxValue))
		}
	}
	return out
}

// kinds has the files that are kept, by extension.
var kinds = map[string]string{
	"pdf":  "pdf",
	"docx": "word", "docm": "word", "dotx": "word", "dotm": "word",
	"xlsx": "excel", "xlsm": "excel", "xltx": "excel", "xltm": "excel",
	"pptx": "powerpoint", "pptm": "powerpoint", "potx": "powerpoint", "ppsx": "powerpoint",
	"csv": "csv", "tsv": "csv", "parquet": "parquet",
	"md": "markdown", "markdown": "markdown", "json": "json", "html": "html", "htm": "html", "css": "css",
	"txt": "text", "log": "text", "xml": "text", "yaml": "text", "yml": "text", "js": "text", "mjs": "text", "ndjson": "text", "jsonl": "text", "sql": "text", "toml": "text",
	"png": "image", "jpg": "image", "jpeg": "image", "gif": "image", "webp": "image", "avif": "image", "svg": "image", "ico": "image", "bmp": "image",
	"zip": "other", "gz": "other", "tgz": "other", "tar": "other", "7z": "other", "doc": "other", "xls": "other", "ppt": "other", "bin": "other",
}

// types has the media types that make a file of a body without a name. Those
// of answers to programs, such as application/json, do not.
var types = map[string]string{
	"application/pdf": "pdf",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   "word",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         "excel",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": "powerpoint",
	"text/csv": "csv", "text/tab-separated-values": "csv", "application/vnd.apache.parquet": "parquet",
	"text/markdown": "markdown", "text/html": "html", "text/css": "css",
	"application/zip": "other", "application/gzip": "other", "application/octet-stream": "other",
}

// kindOf returns the kind of a file, or "" if this is not one. named says that
// the name was given as that of a file.
func kindOf(name, typ string, named bool) string {
	if k := kinds[strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))]; k != "" {
		return k
	}
	if k := types[typ]; k != "" {
		return k
	}
	if strings.HasPrefix(typ, "image/") {
		return "image"
	}
	if !named {
		return ""
	}
	if typ == "application/json" {
		return "json"
	}
	if strings.HasPrefix(typ, "text/") {
		return "text"
	}
	return "other"
}

func short(s string) string { return cut(s, maxText) }

// base returns the last part of a path of any system.
func base(name string) string { return name[strings.LastIndexAny(name, `/\`)+1:] }

// newFile returns the file that a part of a request or a body is, or nil.
func newFile(h map[string][]string, name, urlPath string) *File {
	typ, _, err := mime.ParseMediaType(http.Header(h).Get("Content-Type"))
	if err != nil {
		typ = ""
	}
	named := name != ""
	if !named {
		if name = base(urlPath); path.Ext(name) == "" {
			name = ""
		}
	}
	name = base(name)
	k := kindOf(name, typ, named)
	if k == "" {
		return nil
	}
	return &File{Name: short(name), Type: short(typ), Kind: k}
}

// uploads reads the body of a request if it has files, and the other fields
// of a form with files. Without files, only the fields are read.
func uploads(req *http.Request, held *atomic.Int64, files bool) (out []*File, fields []Field) {
	typ, params, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if typ == "multipart/form-data" && params["boundary"] != "" {
		r := multipart.NewReader(req.Body, params["boundary"])
		size := 0
		for len(out) < maxParts {
			p, err := r.NextRawPart()
			if err != nil {
				break
			}
			if p.FileName() == "" {
				b, _ := io.ReadAll(io.LimitReader(p, maxValue+1))
				v := cut(string(b), maxValue)
				if size += len(p.FormName()) + len(v); size <= maxHeaders {
					fields = append(fields, Field{short(p.FormName()), v})
				}
				continue
			}
			if !files {
				continue
			}
			if f := newFile(p.Header, p.FileName(), ""); f != nil {
				f.Upload = true
				f.read(held, p, p.Header.Get("Content-Encoding"))
				out = append(out, f)
			}
		}
		return out, fields
	}
	if !files || req.Method != "PUT" && req.Method != "POST" || req.ContentLength == 0 || req.Header.Get("Content-Range") != "" {
		return nil, nil
	}
	f := newFile(req.Header, fileName(req.Header), req.URL.Path)
	if f == nil || f.Type == "multipart/form-data" || f.Type == "application/x-www-form-urlencoded" || f.Type == "" && req.Method == "POST" {
		return nil, nil
	}
	f.Upload = true
	f.read(held, req.Body, req.Header.Get("Content-Encoding"))
	return []*File{f}, nil
}

// download reads the body of a response if it is a file.
func download(req *http.Request, res *http.Response, held *atomic.Int64) *File {
	if res.StatusCode != 200 || req.Method == "HEAD" || res.ContentLength == 0 {
		return nil
	}
	name := ""
	if req.Method == "GET" { // else it is the name of what was sent
		name = req.URL.Path
	}
	f := newFile(res.Header, fileName(res.Header), name)
	if f == nil || f.Type == "text/event-stream" {
		return nil
	}
	// A path with the name of a file may still give something else.
	if f.Type == "text/html" && f.Kind != "html" {
		f.Kind = "html"
	}
	f.read(held, res.Body, res.Header.Get("Content-Encoding"))
	return f
}

// fileName returns the name in Content-Disposition.
func fileName(h http.Header) string {
	_, params, _ := mime.ParseMediaType(h.Get("Content-Disposition"))
	return params["filename"]
}

// counted adds to held what goes through it.
type counted struct {
	r    io.Reader
	held *atomic.Int64
}

func (c counted) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.held.Add(int64(n))
	return n, err
}

// read takes the content from r. Size is that of the file itself. The size of
// f.body stays in held.
func (f *File) read(held *atomic.Int64, r io.Reader, encodings string) {
	var b bytes.Buffer
	n, err := io.Copy(&b, io.LimitReader(counted{r, held}, maxFile+1))
	defer func() { held.Add(int64(len(f.body)) - n) }()
	f.Size = n
	if n > maxFile {
		more, _ := io.Copy(io.Discard, r)
		f.Size += more
		f.Why = "large"
		return
	}
	if err != nil {
		f.Why = "broken"
		if errors.Is(err, errGivenUp) {
			f.Why = "busy"
		}
		return
	}
	var list []string
	for _, e := range strings.Split(encodings, ",") {
		if e = strings.ToLower(strings.TrimSpace(e)); e != "" && e != "identity" {
			list = append(list, e)
		}
	}
	body := b.Bytes()
	for i := len(list) - 1; i >= 0; i-- { // the last one was applied last
		body, err = decode(body, list[i])
		if err != nil {
			f.Why = "encoded"
			if err == errLarge {
				f.Why = "large"
			}
			return
		}
	}
	if body == nil || cap(body) > len(body)+len(body)/4 {
		body = append(make([]byte, 0, len(body)), body...)
	}
	f.body, f.Size = body, int64(len(body))
}

var errLarge = errors.New("the file is too large")

func decode(b []byte, encoding string) ([]byte, error) {
	var r io.Reader
	var err error
	switch encoding {
	case "gzip", "x-gzip":
		r, err = gzip.NewReader(bytes.NewReader(b))
	case "deflate":
		r, err = zlib.NewReader(bytes.NewReader(b))
	case "aws-chunked": // clients of S3: like chunks, with signatures
		r = httputil.NewChunkedReader(bytes.NewReader(b))
	default:
		err = errors.ErrUnsupported
	}
	if err != nil {
		return nil, err
	}
	out, err := io.ReadAll(io.LimitReader(r, maxFile+1))
	if err == nil && len(out) > maxFile {
		err = errLarge
	}
	return out, err
}
