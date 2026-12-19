// Command syscalls checks system calls from inside a container. The tests of
// package container run it: syscalls NAME runs one check and prints "ok".
package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

var checks = map[string]func(){}

var failed bool

func check(ok bool, format string, args ...any) {
	if !ok {
		failed = true
		fmt.Printf("FAIL "+format+"\n", args...)
	}
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

// helper starts this program again, to run helpers[name]. Its output is read
// with line, and it goes on when a line is written to it.
type helper struct {
	*exec.Cmd
	in  *os.File
	out *os.File
}

var helpers = map[string]func(args []string){}

func start(name string, args ...string) *helper {
	h := &helper{Cmd: exec.Command("/proc/self/exe", append([]string{"-" + name}, args...)...)}
	r, w, err := os.Pipe()
	must(err)
	r2, w2, err := os.Pipe()
	must(err)
	h.Stdin, h.Stdout, h.Stderr = r, w2, os.Stdout
	h.in, h.out = w, r2
	must(h.Start())
	r.Close()
	w2.Close()
	return h
}

func (h *helper) line() string {
	var s []byte
	b := make([]byte, 1)
	for {
		n, err := h.out.Read(b)
		if n == 0 || err != nil || b[0] == '\n' {
			return string(s)
		}
		s = append(s, b[0])
	}
}

func (h *helper) next() { h.in.WriteString("\n") }

func (h *helper) end() {
	h.in.Close()
	h.Wait()
	h.out.Close()
}

// pause waits for helper.next; it reports false after helper.end.
func pause() bool {
	b := make([]byte, 1)
	n, _ := os.Stdin.Read(b)
	return n > 0
}

func within(d time.Duration, f func() bool) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if f() {
			return true
		}
	}
	return f()
}

func main() {
	name := os.Args[1]
	if h, ok := strings.CutPrefix(name, "-"); ok {
		helpers[h](os.Args[2:])
		return
	}
	checks[name]()
	if failed {
		os.Exit(1)
	}
	fmt.Println("ok")
}
