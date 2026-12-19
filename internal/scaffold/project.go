package scaffold

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io/fs"
	"path"
	"regexp"
	"strings"
)

// A Project is the directory that the files are made for.
type Project struct {
	FS   fs.FS
	Name string // of the directory
}

// Has reports whether the project has a file of the name.
func (p *Project) Has(name string) bool {
	fi, err := fs.Stat(p.FS, name)
	return err == nil && !fi.IsDir()
}

// dir reports whether the project has a directory of the name.
func (p *Project) dir(name string) bool {
	fi, err := fs.Stat(p.FS, name)
	return err == nil && fi.IsDir()
}

func (p *Project) read(name string) []byte {
	b, _ := fs.ReadFile(p.FS, name)
	return b
}

// glob returns the files that match pattern, in the top directory and the
// ones below it.
func (p *Project) glob(pattern string) []string {
	m, _ := fs.Glob(p.FS, pattern)
	n, _ := fs.Glob(p.FS, path.Join("*", pattern))
	return append(m, n...)
}

// firstLine returns the first line of a file that is not empty or a comment.
func (p *Project) firstLine(name string) string {
	s := bufio.NewScanner(bytes.NewReader(p.read(name)))
	for s.Scan() {
		if l := strings.TrimSpace(s.Text()); l != "" && !strings.HasPrefix(l, "#") {
			return l
		}
	}
	return ""
}

// match returns the first group of re in a file.
func (p *Project) match(name string, re *regexp.Regexp) string {
	if m := re.FindSubmatch(p.read(name)); m != nil {
		return string(m[1])
	}
	return ""
}

// packageJSON is what bacon reads of package.json.
type packageJSON struct {
	Main    string            `json:"main"`
	Scripts map[string]string `json:"scripts"`
	Engines struct {
		Node string `json:"node"`
	} `json:"engines"`
}

func (p *Project) packageJSON() packageJSON {
	var pj packageJSON
	json.Unmarshal(p.read("package.json"), &pj)
	return pj
}
