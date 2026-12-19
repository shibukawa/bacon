package scaffold

import (
	"io/fs"
	"path"
	"regexp"
	"strings"
)

// The versions offered when the project does not tell its own.
const (
	goVersion     = "1.27"
	pythonVersion = "3.13"
	nodeVersion   = "24"
	rustVersion   = "1"
	javaVersion   = "21"
	phpVersion    = "8.4"
	dotnetVersion = "10.0"
)

var (
	goLine       = regexp.MustCompile(`(?m)^go\s+(\d+\.\d+)`)
	cargoName    = regexp.MustCompile(`(?ms)^\[package\][^\[]*?^name\s*=\s*"([^"]+)"`)
	cargoBin     = regexp.MustCompile(`(?ms)^\[\[bin\]\][^\[]*?^name\s*=\s*"([^"]+)"`)
	rustChannel  = regexp.MustCompile(`(?m)^channel\s*=\s*"(\d+\.\d+(?:\.\d+)?)"`)
	majorVersion = regexp.MustCompile(`(\d+(?:\.\d+)?)`)
	pyProjectPy  = regexp.MustCompile(`(?m)^requires-python\s*=\s*"[^"\d]*(\d+\.\d+)`)
	targetFw     = regexp.MustCompile(`<TargetFramework>net(\d+\.\d+)</TargetFramework>`)
)

func port(def string) Question {
	return Question{Key: "port", Prompt: "What port does your application listen on?", Default: def, Optional: def == ""}
}

func version(prompt, def string) Question {
	return Question{Key: "version", Prompt: prompt, Default: def}
}

func or(s, def string) string {
	if s != "" {
		return s
	}
	return def
}

var platforms = []*Platform{
	{
		Name:     "Go",
		template: "go.Dockerfile",
		detect:   func(p *Project) bool { return p.Has("go.mod") },
		ask: func(p *Project) []Question {
			return []Question{
				version("What version of Go do you want to use?", or(p.match("go.mod", goLine), goVersion)),
				{Key: "main", Prompt: "What is the relative path of the main package?", Default: goMain(p)},
				port("8080"),
			}
		},
	},
	{
		Name:     "Python",
		template: "python.Dockerfile",
		detect: func(p *Project) bool {
			return p.Has("requirements.txt") || p.Has("pyproject.toml") || p.Has("setup.py")
		},
		ask: func(p *Project) []Question {
			v := or(p.match(".python-version", majorVersion), p.match("pyproject.toml", pyProjectPy))
			return []Question{
				version("What version of Python do you want to use?", or(v, pythonVersion)),
				port("8000"),
				{Key: "command", Prompt: "What is the command to run your application?", Default: pythonCommand(p)},
			}
		},
		facts: func(p *Project, _ map[string]string, d map[string]any) {
			d["requirements"] = p.Has("requirements.txt")
		},
		ignore: []string{"__pycache__/", "*.py[cod]", ".venv/", "venv/", ".pytest_cache/", ".mypy_cache/"},
	},
	{
		Name:     "Node",
		template: "node.Dockerfile",
		detect:   func(p *Project) bool { return p.Has("package.json") },
		ask: func(p *Project) []Question {
			pj := p.packageJSON()
			v := or(p.match(".nvmrc", majorVersion), p.match(".node-version", majorVersion))
			v = or(v, majorVersion.FindString(pj.Engines.Node))
			pm := "npm"
			switch {
			case p.Has("pnpm-lock.yaml"):
				pm = "pnpm"
			case p.Has("yarn.lock"):
				pm = "yarn"
			}
			// The commands of the package manager that the user chooses.
			build := func(a map[string]string) string {
				if pj.Scripts["build"] == "" {
					return ""
				}
				return a["pm"] + " run build"
			}
			start := func(a map[string]string) string {
				switch {
				case pj.Scripts["start"] != "":
					return a["pm"] + " start"
				case pj.Main != "":
					return "node " + pj.Main
				}
				return "node index.js"
			}
			return []Question{
				version("What version of Node do you want to use?", or(v, nodeVersion)),
				{Key: "pm", Prompt: "Which package manager do you want to use?", Default: pm, Choices: []string{"npm", "yarn", "pnpm"}},
				{Key: "build", Prompt: "What command builds your application (empty for none)?", Follow: build, Optional: true},
				{Key: "output", Prompt: "What directory is your build output in?", Default: "dist",
					When: func(a map[string]string) bool { return a["build"] != "" }},
				{Key: "command", Prompt: "What command do you want to use to start the app?", Follow: start},
				port("3000"),
			}
		},
		facts: func(p *Project, a map[string]string, d map[string]any) {
			lock := map[string]string{"npm": "package-lock.json", "yarn": "yarn.lock", "pnpm": "pnpm-lock.yaml"}[a["pm"]]
			if !p.Has(lock) {
				lock = ""
			}
			d["lock"] = lock
			var prod, all, cache string
			switch a["pm"] {
			case "yarn":
				cache = "/usr/local/share/.cache/yarn"
				all = "yarn install"
				if lock != "" {
					all += " --frozen-lockfile"
				}
				prod = all + " --production"
			case "pnpm":
				cache = "/root/.local/share/pnpm/store"
				all = "pnpm install"
				if lock != "" {
					all += " --frozen-lockfile"
				}
				prod = all + " --prod"
			default:
				cache = "/root/.npm"
				all = "npm install"
				if lock != "" {
					all = "npm ci"
				}
				prod = all + " --omit=dev"
			}
			d["install"], d["installProd"], d["cache"] = all, prod, cache
			d["corepack"] = a["pm"] != "npm"
			d["output"] = strings.Trim(path.Clean("/"+a["output"]), "/")
		},
		ignore: []string{"node_modules/", "npm-debug.log*", "yarn-error.log*", ".next/", ".nuxt/", "coverage/"},
	},
	{
		Name:     "Rust",
		template: "rust.Dockerfile",
		detect:   func(p *Project) bool { return p.Has("Cargo.toml") },
		ask: func(p *Project) []Question {
			bin := or(p.match("Cargo.toml", cargoBin), p.match("Cargo.toml", cargoName))
			return []Question{
				version("What version of Rust do you want to use?", or(p.match("rust-toolchain.toml", rustChannel), or(p.match("rust-toolchain", majorVersion), rustVersion))),
				{Key: "binary", Prompt: "What is the name of the program that Cargo builds?", Default: or(bin, p.Name)},
				port("8000"),
			}
		},
		facts: func(p *Project, _ map[string]string, d map[string]any) {
			d["locked"] = p.Has("Cargo.lock")
		},
		ignore: []string{"target/"},
	},
	{
		Name:     "Java",
		template: "java.Dockerfile",
		detect:   func(p *Project) bool { return p.Has("pom.xml") },
		ask: func(p *Project) []Question {
			return []Question{
				version("What version of Java do you want to use?", javaVersion),
				port("8080"),
			}
		},
		ignore: []string{"target/", ".mvn/wrapper/maven-wrapper.jar"},
	},
	{
		Name:     "PHP",
		template: "php.Dockerfile",
		detect: func(p *Project) bool {
			return p.Has("composer.json") || p.Has("index.php")
		},
		ask: func(p *Project) []Question {
			return []Question{
				version("What version of PHP do you want to use?", phpVersion),
				{Key: "port", Prompt: "What port on this machine do you want the site on?", Default: "9000"},
			}
		},
		facts: func(p *Project, _ map[string]string, d map[string]any) {
			d["composer"] = p.Has("composer.json")
		},
		ignore: []string{"vendor/"},
		port:   "80", // Apache's
	},
	{
		Name:     "ASP.NET",
		template: "dotnet.Dockerfile",
		detect:   func(p *Project) bool { return len(p.glob("*.csproj")) > 0 },
		ask: func(p *Project) []Question {
			proj := ""
			if cs := p.glob("*.csproj"); len(cs) > 0 {
				proj = cs[0]
			}
			return []Question{
				version("What version of .NET do you want to use?", or(p.match(proj, targetFw), dotnetVersion)),
				{Key: "project", Prompt: "Which project do you want to run?", Default: proj},
				port("8080"),
			}
		},
		facts: func(p *Project, a map[string]string, d map[string]any) {
			d["assembly"] = strings.TrimSuffix(path.Base(a["project"]), path.Ext(a["project"]))
		},
		ignore: []string{"bin/", "obj/", "*.user"},
	},
	{
		Name:     "Other",
		template: "other.Dockerfile",
		ask: func(p *Project) []Question {
			return []Question{port("")}
		},
	},
}

// goMain returns the main package: the directory, if there is one, or the
// one directory in cmd.
func goMain(p *Project) string {
	if p.Has("main.go") {
		return "."
	}
	if cmds, _ := fs.Glob(p.FS, "cmd/*/main.go"); len(cmds) > 0 {
		return "./" + path.Dir(cmds[0])
	}
	return "."
}

// pythonCommand guesses how the application starts.
func pythonCommand(p *Project) string {
	switch {
	case p.Has("manage.py"):
		return "python manage.py runserver 0.0.0.0:8000"
	case p.Has("main.py"):
		return "python main.py"
	case p.Has("app.py"):
		return "python app.py"
	}
	return "python -m " + strings.ReplaceAll(p.Name, "-", "_")
}
