// Command genbdf copies the viewer of BDF documents from its npm packages into
// web/bdf: only the files that are used, with imports that a browser finds
// without a bundler. The version has to be that of the module
// github.com/shibukawa/bdf, whose documents it shows.
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

const version = "0.2.1"

// integrity has the hashes of the packages in the registry.
var integrity = map[string]string{
	"core":   "sha512-KhjSGURsPkeAOw79BNk7Zm+tngLw9lU/FfmMAMeNK/LST8TSruKAGuH4IZj5DZHvJZ81hGbUfVI+igM3aygV5Q==",
	"render": "sha512-2YbAVvF1oDxpeFU2HSQILo/YeQc69XUUKlEhDAi5equ2XOj9AUkdfqx1LvnkPE1LnusMw7UZzM6iggTixDx8OQ==",
	"viewer": "sha512-WuNGOcdtOczBOS5OtGNjJRPGVlQbwEThZVhZ7aIFMXRG6Paau+IIurRL3kk7uLaoYiSEu7gNfh023IeugkY+6A==",
}

var (
	imports = regexp.MustCompile(`(from ?|import ?\(?)"([^"]+)"`)
	workers = regexp.MustCompile(`new URL\("([^"]+)", import\.meta\.url\)`)
	mapLine = regexp.MustCompile(`(?m)^//# sourceMappingURL=.*\n?`)
)

// fetch returns the files of a package by "<package>/<name in dist>".
func fetch(files map[string][]byte, name, sum string) error {
	res, err := http.Get(fmt.Sprintf("https://registry.npmjs.org/@bdfkit/%s/-/%s-%s.tgz", name, name, version))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if h := sha512.Sum512(b); "sha512-"+base64.StdEncoding.EncodeToString(h[:]) != sum {
		return fmt.Errorf("%s has another hash (status %s)", name, res.Status)
	}
	z, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return err
	}
	for r := tar.NewReader(z); ; {
		h, err := r.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if b, err = io.ReadAll(r); err != nil {
			return err
		}
		files[name+"/"+strings.TrimPrefix(strings.TrimPrefix(h.Name, "package/"), "dist/")] = b
	}
}

func main() {
	log.SetFlags(0)
	files := map[string][]byte{}
	for name, sum := range integrity {
		if err := fetch(files, name, sum); err != nil {
			log.Fatal(err)
		}
	}
	out := filepath.Join("web", "bdf")
	if err := os.RemoveAll(out); err != nil {
		log.Fatal(err)
	}
	write := func(name string, b []byte) {
		to := filepath.Join(out, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			log.Fatal(err)
		}
		if err := os.WriteFile(to, b, 0o644); err != nil {
			log.Fatal(err)
		}
	}
	done := map[string]bool{}
	var add func(name string)
	add = func(name string) {
		if done[name] {
			return
		}
		done[name] = true
		b, ok := files[name]
		if !ok {
			log.Fatalf("%s is not in the packages", name)
		}
		s := strings.ReplaceAll(mapLine.ReplaceAllString(string(b), ""), "\r\n", "\n")
		s = imports.ReplaceAllStringFunc(s, func(m string) string {
			p := imports.FindStringSubmatch(m)
			to := p[2]
			if pkg, ok := strings.CutPrefix(to, "@bdfkit/"); ok {
				to = "../" + pkg + "/index.js"
			} else if !strings.HasPrefix(to, ".") {
				return m // in a comment or text
			}
			add(path.Join(path.Dir(name), to))
			return p[1] + `"` + to + `"`
		})
		for _, p := range workers.FindAllStringSubmatch(s, -1) {
			add(path.Join(path.Dir(name), p[1]))
		}
		write(name, []byte(s))
	}
	add("viewer/index.js")
	write("LICENSE", files["viewer/LICENSE"])
}
