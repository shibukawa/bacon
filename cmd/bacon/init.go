package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/term"

	"github.com/shibukawa/bacon/internal/scaffold"
)

// cmdInit makes the files that put the project in the current directory into
// a container, as docker init does, which comes only with Docker Desktop.
func cmdInit(args []string) int {
	fs := newFlags("init")
	parseFlags(fs, "init", args, "")
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "%s init takes no arguments.\n", prog())
		return 1
	}
	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", prog(), err)
		return 1
	}
	return initProject(dir, os.Stdin, os.Stdout)
}

// initProject asks its questions on out and reads the answers from in, one a
// line; at the end of in, the rest take their defaults.
func initProject(dir string, in io.Reader, out io.Writer) int {
	f, tty := in.(*os.File)
	ask := &asker{in: bufio.NewReader(in), out: out, echo: !tty || !term.IsTerminal(int(f.Fd()))}
	fmt.Fprintf(out, "Welcome to %s init. It makes these files for your project:\n", prog())
	for _, f := range scaffold.Files {
		fmt.Fprintf(out, "  - %s\n", f)
	}
	fmt.Fprintln(out, "Press Enter to take the answer in [brackets].")
	fmt.Fprintln(out)

	var exist []string
	for _, f := range scaffold.Files {
		if _, err := os.Lstat(filepath.Join(dir, f)); err == nil {
			exist = append(exist, f)
		}
	}
	if len(exist) > 0 {
		fmt.Fprintf(out, "These files exist already: %s\n", strings.Join(exist, ", "))
		if !ask.yes("Do you want to replace them?") {
			fmt.Fprintln(out, "Nothing was changed.")
			return 1
		}
	}

	p := &scaffold.Project{FS: os.DirFS(dir), Name: filepath.Base(dir)}
	var names []string
	for _, pl := range scaffold.Platforms() {
		names = append(names, pl.Name)
	}
	pl := scaffold.Lookup(ask.question(scaffold.Question{
		Prompt: "What application platform does your project use?", Default: scaffold.Detect(p).Name, Choices: names,
	}))
	answers := map[string]string{}
	for _, q := range pl.Questions(p) {
		if q, ok := q.Ask(answers); ok {
			answers[q.Key] = ask.question(q)
		}
	}
	files, err := pl.Render(p, answers, prog())
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s init: %v\n", prog(), err)
		return 1
	}
	fmt.Fprintln(out)
	for _, f := range scaffold.Files {
		if err := os.WriteFile(filepath.Join(dir, f), files[f], 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "%s init: %v\n", prog(), err)
			return 1
		}
		fmt.Fprintf(out, "CREATED: %s\n", f)
	}
	fmt.Fprintf(out, "\nYour project is ready to run in a container. Start it with:\n\n  %s compose up --build\n", prog())
	if answers["port"] != "" {
		fmt.Fprintf(out, "\nIt is then at http://localhost:%s.\n", answers["port"])
	}
	fmt.Fprintln(out, "\nREADME.Docker.md tells more.")
	return 0
}

type asker struct {
	in  *bufio.Reader
	out io.Writer
	eof bool
	// echo writes the answers, which a terminal shows by itself.
	echo bool
}

// line reads an answer; at the end of the input it returns "", which takes
// the default.
func (a *asker) line() string {
	if a.eof {
		fmt.Fprintln(a.out)
		return ""
	}
	s, err := a.in.ReadString('\n')
	s = strings.TrimSpace(s)
	if errors.Is(err, io.EOF) {
		a.eof = true
	}
	if a.echo || a.eof {
		fmt.Fprintln(a.out, s)
	}
	return s
}

func (a *asker) yes(prompt string) bool {
	for {
		fmt.Fprintf(a.out, "? %s (y/N) ", prompt)
		switch strings.ToLower(a.line()) {
		case "y", "yes":
			return true
		case "", "n", "no":
			return false
		}
	}
}

// question asks q until the answer is one that it takes. A choice may be
// given by its number as well.
func (a *asker) question(q scaffold.Question) string {
	if len(q.Choices) > 0 {
		fmt.Fprintf(a.out, "? %s\n", q.Prompt)
		for i, c := range q.Choices {
			fmt.Fprintf(a.out, "  %d) %s\n", i+1, c)
		}
	}
	for {
		prompt := q.Prompt
		if len(q.Choices) > 0 {
			prompt = "Choose"
		}
		if q.Default != "" {
			fmt.Fprintf(a.out, "? %s [%s] ", prompt, q.Default)
		} else {
			fmt.Fprintf(a.out, "? %s ", prompt)
		}
		s := a.line()
		if s == "" {
			if q.Default != "" || q.Optional {
				return q.Default
			}
			if a.eof {
				return ""
			}
			continue
		}
		if len(q.Choices) == 0 {
			if q.Key == "port" {
				if n, err := strconv.Atoi(s); err != nil || n < 1 || n > 65535 {
					fmt.Fprintln(a.out, "  A port is a number from 1 to 65535.")
					if a.eof {
						return q.Default
					}
					continue
				}
			}
			return s
		}
		if n, err := strconv.Atoi(s); err == nil && n >= 1 && n <= len(q.Choices) {
			return q.Choices[n-1]
		}
		if i := slices.IndexFunc(q.Choices, func(c string) bool { return strings.EqualFold(c, s) }); i >= 0 {
			return q.Choices[i]
		}
		fmt.Fprintf(a.out, "  Choose one of: %s\n", strings.Join(q.Choices, ", "))
		if a.eof {
			return q.Default
		}
	}
}
