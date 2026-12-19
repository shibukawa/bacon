// Package scaffold makes the files that put a project into a container:
// a Dockerfile, compose.yaml, .dockerignore and README.Docker.md, as docker
// init does. It looks at the project to tell its platform and to choose the
// answers that the user is offered.
package scaffold

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"text/template"

	"github.com/google/shlex"
)

//go:embed templates
var templates embed.FS

// Files are the names of the files that Write makes, in this order.
var Files = []string{"Dockerfile", "compose.yaml", ".dockerignore", "README.Docker.md"}

// A Question is asked of the user; an empty answer takes Default.
type Question struct {
	Key     string
	Prompt  string
	Default string
	Choices []string // the answer must be one of these, if any
	// Optional questions take "" for an answer, and have no default.
	Optional bool
	// When, if set, tells whether to ask, from the answers so far.
	When func(answers map[string]string) bool
	// Follow, if set, gives the default from the answers so far.
	Follow func(answers map[string]string) string
}

// Ask returns q to ask after the answers so far, with its default, or false
// if it is not to be asked.
func (q Question) Ask(answers map[string]string) (Question, bool) {
	if q.When != nil && !q.When(answers) {
		return q, false
	}
	if q.Follow != nil {
		q.Default = q.Follow(answers)
	}
	return q, true
}

// A Platform is a kind of project: Go, Python, Node and so on.
type Platform struct {
	Name     string
	template string // of the Dockerfile, in templates
	detect   func(p *Project) bool
	ask      func(p *Project) []Question
	// facts adds to the answers what the templates need besides them.
	facts func(p *Project, a map[string]string, data map[string]any)
	// ignore are more patterns for .dockerignore.
	ignore []string
	// port is what the application listens on in the container, if not the
	// port it was asked for.
	port string
}

// Platforms are the platforms that bacon knows, with Other last.
func Platforms() []*Platform { return platforms }

// Lookup returns the platform of a name, in any case.
func Lookup(name string) *Platform {
	for _, p := range platforms {
		if strings.EqualFold(p.Name, name) {
			return p
		}
	}
	return nil
}

// Detect returns the platform of the project: Other if there is none.
func Detect(p *Project) *Platform {
	for _, pl := range platforms {
		if pl.detect != nil && pl.detect(p) {
			return pl
		}
	}
	return platforms[len(platforms)-1]
}

// Questions returns what to ask of the user for a project of the platform.
func (pl *Platform) Questions(p *Project) []Question { return pl.ask(p) }

// Render returns the contents of Files for the answers to Questions. prog is
// the name of the docker command, as the files tell how to use them.
func (pl *Platform) Render(p *Project, answers map[string]string, prog string) (map[string][]byte, error) {
	data := map[string]any{"Prog": prog, "Platform": pl.Name}
	for k, v := range answers {
		data[k] = v
	}
	port := answers["port"]
	data["containerPort"] = port
	if pl.port != "" && port != "" {
		data["containerPort"] = pl.port
	}
	if pl.facts != nil {
		pl.facts(p, answers, data)
	}
	funcs := template.FuncMap{
		// exec turns a command line into the JSON form of CMD.
		"exec": func(cmd string) (string, error) {
			args, err := shlex.Split(cmd)
			if err != nil {
				return "", fmt.Errorf("command %q: %w", cmd, err)
			}
			if len(args) == 0 {
				return "", fmt.Errorf("no command")
			}
			b, err := json.Marshal(args)
			return string(b), err
		},
	}
	out := map[string][]byte{}
	for name, tmpl := range map[string]string{
		"Dockerfile":       pl.template,
		"compose.yaml":     "compose.yaml",
		"README.Docker.md": "README.Docker.md",
		".dockerignore":    "dockerignore",
	} {
		t, err := template.New(tmpl).Funcs(funcs).Option("missingkey=zero").ParseFS(templates, path.Join("templates", tmpl))
		if err != nil {
			return nil, err
		}
		var b bytes.Buffer
		if err := t.Execute(&b, data); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out[name] = squeeze(b.Bytes())
	}
	if len(pl.ignore) > 0 {
		out[".dockerignore"] = append(out[".dockerignore"], "\n# "+pl.Name+"\n"+strings.Join(pl.ignore, "\n")+"\n"...)
	}
	return out, nil
}

// squeeze leaves at most one empty line between lines, which templates with
// conditions would otherwise leave more of.
func squeeze(b []byte) []byte {
	for bytes.Contains(b, []byte("\n\n\n")) {
		b = bytes.ReplaceAll(b, []byte("\n\n\n"), []byte("\n\n"))
	}
	return append(bytes.TrimRight(b, "\n"), '\n')
}
