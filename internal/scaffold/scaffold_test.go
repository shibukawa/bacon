package scaffold

import (
	"bytes"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/moby/buildkit/frontend/dockerfile/parser"
)

func file(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }

// defaults answers the questions as the user who presses Enter.
func defaults(p *Project, pl *Platform) map[string]string {
	a := map[string]string{}
	for _, q := range pl.Questions(p) {
		if q, ok := q.Ask(a); ok {
			a[q.Key] = q.Default
		}
	}
	return a
}

func TestPlatforms(t *testing.T) {
	for _, tc := range []struct {
		platform string
		files    fstest.MapFS
		want     map[string][]string // in each file
	}{
		{"Go", fstest.MapFS{"go.mod": file("module x\n\ngo 1.25.1\n"), "cmd/srv/main.go": file("package main")}, map[string][]string{
			"Dockerfile":   {"ARG GO_VERSION=1.25\n", "go build -o /bin/server ./cmd/srv\n", "EXPOSE 8080\n"},
			"compose.yaml": {"- 8080:8080\n"},
		}},
		{"Python", fstest.MapFS{"requirements.txt": file("flask\n"), "app.py": file(""), ".python-version": file("3.12.4\n")}, map[string][]string{
			"Dockerfile":    {"ARG PYTHON_VERSION=3.12\n", "pip install -r requirements.txt", `CMD ["python","app.py"]`},
			".dockerignore": {"__pycache__/"},
		}},
		{"Python", fstest.MapFS{"pyproject.toml": file("[project]\nrequires-python = \">=3.11\"\n")}, map[string][]string{
			"Dockerfile": {"ARG PYTHON_VERSION=3.11\n", "pip install .\n", `CMD ["python","-m","proj"]`},
		}},
		{"Node", fstest.MapFS{
			"package.json":      file(`{"scripts": {"build": "tsc", "start": "node dist/index.js"}, "engines": {"node": ">=20"}}`),
			"package-lock.json": file("{}"),
		}, map[string][]string{
			"Dockerfile": {"ARG NODE_VERSION=20\n", "COPY package.json package-lock.json ./", "npm ci --omit=dev\n", "RUN npm run build\n",
				"COPY --from=build /usr/src/app/dist ./dist\n", `CMD ["npm","start"]`},
			"compose.yaml": {"- 3000:3000\n"},
		}},
		{"Node", fstest.MapFS{"package.json": file(`{"main": "server.js"}`), "pnpm-lock.yaml": file("")}, map[string][]string{
			"Dockerfile": {"RUN corepack enable\n", "pnpm install --frozen-lockfile --prod\n", `CMD ["node","server.js"]`},
		}},
		{"Rust", fstest.MapFS{"Cargo.toml": file("[package]\nname = \"hello\"\nversion = \"0.1.0\"\n"), "Cargo.lock": file("")}, map[string][]string{
			"Dockerfile": {"cargo build --locked --release", "cp ./target/release/hello /bin/server"},
		}},
		{"Java", fstest.MapFS{"pom.xml": file("<project/>")}, map[string][]string{
			"Dockerfile": {"ARG JAVA_VERSION=21\n", "mvn --batch-mode -DskipTests package"},
		}},
		{"PHP", fstest.MapFS{"composer.json": file("{}"), "index.php": file("")}, map[string][]string{
			"Dockerfile":   {"FROM composer:lts AS deps", "FROM php:8.4-apache AS final", "COPY --from=deps /app/vendor/"},
			"compose.yaml": {"- 9000:80\n"},
		}},
		{"ASP.NET", fstest.MapFS{"Web/Web.csproj": file("<Project><PropertyGroup><TargetFramework>net9.0</TargetFramework></PropertyGroup></Project>")}, map[string][]string{
			"Dockerfile": {"ARG DOTNET_VERSION=9.0\n", `dotnet publish "Web/Web.csproj"`, `ENTRYPOINT ["dotnet", "Web.dll"]`},
		}},
		{"Other", fstest.MapFS{"Makefile": file("")}, map[string][]string{
			"Dockerfile":   {"FROM debian:trixie-slim"},
			"compose.yaml": {"context: .\n"},
		}},
	} {
		t.Run(tc.platform, func(t *testing.T) {
			p := &Project{FS: tc.files, Name: "proj"}
			pl := Detect(p)
			if pl.Name != tc.platform {
				t.Fatalf("detected %s", pl.Name)
			}
			out, err := pl.Render(p, defaults(p, pl), "docker")
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range Files {
				if len(out[f]) == 0 {
					t.Errorf("no %s", f)
				}
			}
			for f, wants := range tc.want {
				for _, w := range wants {
					if !strings.Contains(string(out[f]), w) {
						t.Errorf("%s has no %q:\n%s", f, w, out[f])
					}
				}
			}
			if pl.Name == "Other" && strings.Contains(string(out["compose.yaml"]), "ports:") {
				t.Errorf("compose.yaml has ports without a port:\n%s", out["compose.yaml"])
			}
			if strings.Contains(string(out["Dockerfile"]), "<no value>") {
				t.Errorf("Dockerfile has a missing value:\n%s", out["Dockerfile"])
			}
			res, err := parser.Parse(bytes.NewReader(out["Dockerfile"]))
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := instructions.Parse(res.AST, nil); err != nil {
				t.Fatalf("Dockerfile: %v\n%s", err, out["Dockerfile"])
			}
		})
	}
}

func TestNoPort(t *testing.T) {
	p := &Project{FS: fstest.MapFS{"go.mod": file("module x\n"), "main.go": file("")}, Name: "x"}
	pl := Lookup("go")
	a := defaults(p, pl)
	a["port"] = ""
	out, err := pl.Render(p, a, "bacon")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out["Dockerfile"]), "EXPOSE") || strings.Contains(string(out["compose.yaml"]), "ports:") {
		t.Errorf("a port without one asked:\n%s\n%s", out["Dockerfile"], out["compose.yaml"])
	}
	if !strings.Contains(string(out["Dockerfile"]), "go build -o /bin/server .\n") {
		t.Errorf("main package:\n%s", out["Dockerfile"])
	}
}
