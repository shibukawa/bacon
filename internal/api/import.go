package api

import (
	"archive/tar"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/build"
	"github.com/shibukawa/bacon/internal/image"
)

// imagesImport is POST /images/create?fromSrc= (docker import): an image of
// one layer from a tar of a file system, in the body (fromSrc=-) or at a URL.
func (s *Server) imagesImport(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	src := q.Get("fromSrc")
	if p := q.Get("platform"); p != "" && p != "linux" && p != "linux/"+image.Arch && !strings.HasPrefix(p, "linux/"+image.Arch+"/") {
		writeErr(w, badRequest(fmt.Sprintf("platform %s is not supported (linux/%s only)", p, image.Arch)))
		return
	}
	name, err := repoTag(q.Get("repo"), q.Get("tag"))
	if err != nil {
		writeErr(w, err)
		return
	}
	cfg := map[string]any{}
	if err := applyChanges(cfg, q["changes"]); err != nil {
		writeErr(w, err)
		return
	}
	body := io.Reader(r.Body)
	send := (func(any))(nil)
	if src != "-" {
		u, err := url.Parse(src)
		if err != nil || u.Scheme != "http" && u.Scheme != "https" {
			// Docker would take a path on the daemon's machine here, which a
			// client cannot rely on; docker import sends files in the body.
			writeErr(w, badRequest(fmt.Sprintf("fromSrc must be - or an http(s) URL, not %q", src)))
			return
		}
		req, _ := http.NewRequestWithContext(r.Context(), "GET", u.String(), nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			writeErr(w, badRequest(err.Error()))
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			writeErr(w, badRequest(fmt.Sprintf("download %s: %s", src, resp.Status)))
			return
		}
		send = jsonStream(w)
		send(map[string]string{"status": "Downloading from " + src})
		body = &progressReader{r: resp.Body, total: resp.ContentLength, send: send}
	} else {
		send = jsonStream(w)
	}
	diff, _, err := s.D.Store.AddLayer(func(w io.Writer) error { return copyTar(w, body) })
	if err != nil {
		send(streamError(fmt.Errorf("import: %w", err)))
		return
	}
	comment := q.Get("message")
	if comment == "" {
		comment = "Imported from " + src
	}
	h := history{Created: time.Now().UTC(), Comment: comment}
	im, err := s.D.newImage(nil, nil, []string{diff}, cfg, h, nil, name)
	if err != nil {
		send(streamError(err))
		return
	}
	s.D.event("image", "import", im.ID, nil)
	send(map[string]string{"status": im.ID})
}

// copyTar copies a tar, which may be compressed, uncompressed. It must be a
// tar.
func copyTar(w io.Writer, r io.Reader) error {
	dec, err := build.Decompress(r)
	if err != nil {
		return err
	}
	tr := tar.NewReader(io.TeeReader(dec, w))
	for {
		if _, err := tr.Next(); err == io.EOF {
			break
		} else if err != nil {
			return fmt.Errorf("not a tar archive: %w", err)
		}
	}
	_, err = io.Copy(w, dec) // the rest of the end
	return err
}

// progressReader reports a download in the messages of docker pull.
type progressReader struct {
	r     io.Reader
	n     int64
	total int64
	last  time.Time
	send  func(any)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.n += int64(n)
	if time.Since(p.last) > 200*time.Millisecond || err == io.EOF {
		p.last = time.Now()
		p.send(map[string]any{"status": "Importing", "progressDetail": map[string]int64{"current": p.n, "total": p.total}})
	}
	return n, err
}
