package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/api"
)

// androidExec runs cmd in the container as bacon exec does, with stdin (if
// not nil) as its input, and returns its exit code.
func androidExec(name string, cmd []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	cfg := api.ExecConfig{AttachStdin: stdin != nil, AttachStdout: true, AttachStderr: true, Cmd: cmd}
	e := mustEngine()
	var created struct{ Id string }
	if err := e.do("POST", "/containers/"+url.PathEscape(name)+"/exec", cfg, &created); err != nil {
		return 0, err
	}
	conn, br, err := e.hijack("POST", "/exec/"+created.Id+"/start", map[string]any{"Detach": false, "Tty": false})
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if stdin != nil {
		go func() {
			io.Copy(conn, stdin)
			if cw, ok := conn.(interface{ CloseWrite() error }); ok {
				cw.CloseWrite()
			}
		}()
	}
	demux(br, stdout, stderr)
	var st struct{ ExitCode int }
	if err := e.do("GET", "/exec/"+created.Id+"/json", nil, &st); err != nil {
		return 0, err
	}
	return st.ExitCode, nil
}

// androidOutput is the output of a command in the container, or an error
// with it if the command fails.
func androidOutput(name string, cmd ...string) (string, error) {
	var out bytes.Buffer
	code, err := androidExec(name, cmd, nil, &out, &out)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("%s: exit code %d: %s", strings.Join(cmd, " "), code, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}

// androidPackages lists the packages that are installed.
func androidPackages(name string) ([]string, error) {
	out, err := androidOutput(name, "pm", "list", "packages")
	if err != nil {
		return nil, err
	}
	var l []string
	for _, line := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(strings.TrimSpace(line), "package:"); ok {
			l = append(l, p)
		}
	}
	return l, nil
}

// androidInstall is bacon android install: as adb install, each APK goes to
// the package manager through its input (pm install -S), so no file of it is
// left in the container. It tells which packages were new.
func androidInstall(args []string) int {
	fs := newFlags("android install")
	launch := fs.Bool("launch", false, "start the app afterwards (with one APK)")
	parseFlags(fs, "android install", args, "[OPTIONS] CONTAINER APK...")
	if fs.NArg() < 2 {
		fmt.Fprintf(os.Stderr, "%s android install requires at least 2 arguments.\n", prog())
		return 1
	}
	name, apks := fs.Arg(0), fs.Args()[1:]
	if *launch && len(apks) != 1 {
		fmt.Fprintf(os.Stderr, "%s: --launch takes one APK\n", prog())
		return 1
	}
	var last string
	for _, apk := range apks {
		f, err := os.Open(apk)
		if err != nil {
			return fail(err)
		}
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return fail(err)
		}
		before, err := androidPackages(name)
		if err != nil {
			f.Close()
			return fail(err)
		}
		// -r: replace an installed version; -g: grant the permissions it
		// asks for, as adb install -g, since there is nobody to ask.
		var out bytes.Buffer
		code, err := androidExec(name, []string{"pm", "install", "-r", "-g", "-S", strconv.FormatInt(st.Size(), 10)}, f, &out, &out)
		f.Close()
		if err != nil {
			return fail(err)
		}
		msg := strings.TrimSpace(out.String())
		if code != 0 || !strings.Contains(msg, "Success") {
			fmt.Fprintf(os.Stderr, "%s: %s: %s\n", prog(), filepath.Base(apk), msg)
			return 1
		}
		after, err := androidPackages(name)
		if err != nil {
			return fail(err)
		}
		var added []string
		for _, p := range after {
			if !slices.Contains(before, p) {
				added = append(added, p)
			}
		}
		switch len(added) {
		case 0:
			fmt.Printf("%s: installed (an update)\n", filepath.Base(apk))
		default:
			fmt.Printf("%s: installed %s\n", filepath.Base(apk), strings.Join(added, ", "))
			last = added[0]
		}
	}
	if *launch {
		if last == "" {
			fmt.Fprintf(os.Stderr, "%s: the package was installed before; start it with %s android launch %s PACKAGE\n", prog(), prog(), name)
			return 1
		}
		return androidStart(name, last)
	}
	return 0
}

// androidLaunch is bacon android launch: it starts an app as its icon in
// the launcher does.
func androidLaunch(args []string) int {
	fs := newFlags("android launch")
	parseFlags(fs, "android launch", args, "CONTAINER PACKAGE")
	if fs.NArg() != 2 {
		fmt.Fprintf(os.Stderr, "%s android launch requires 2 arguments.\n", prog())
		return 1
	}
	return androidStart(fs.Arg(0), fs.Arg(1))
}

func androidStart(name, pkg string) int {
	// The launcher's activity of the package, as the launcher finds it.
	out, err := androidOutput(name, "cmd", "package", "resolve-activity", "--brief",
		"-a", "android.intent.action.MAIN", "-c", "android.intent.category.LAUNCHER", pkg)
	if err != nil {
		return fail(err)
	}
	lines := strings.Fields(out)
	if len(lines) == 0 || !strings.Contains(lines[len(lines)-1], "/") {
		fmt.Fprintf(os.Stderr, "%s: %s has no activity to launch\n", prog(), pkg)
		return 1
	}
	if _, err := androidOutput(name, "am", "start", "-W", "-n", lines[len(lines)-1]); err != nil {
		return fail(err)
	}
	fmt.Printf("started %s\n", lines[len(lines)-1])
	return 0
}

// androidLogcat is bacon android logcat: Android's log, as adb logcat shows
// it, until Ctrl+C. With --package only that app's lines, of the process it
// runs as now (logcat --pid). The rest of the arguments go to logcat.
func androidLogcat(args []string) int {
	fs := newFlags("android logcat")
	pkg := fs.StringP("package", "p", "", "only the lines of this app's process")
	parseFlags(fs, "android logcat", args, "[OPTIONS] CONTAINER [LOGCAT ARGS...]")
	if fs.NArg() < 1 {
		fmt.Fprintf(os.Stderr, "%s android logcat requires at least 1 argument.\n", prog())
		return 1
	}
	name := fs.Arg(0)
	largs := fs.Args()[1:]
	if *pkg != "" {
		// A few seconds for the process to start: right after install and
		// launch, am start may have gone to the old process, which the
		// update kills, and the new one comes a moment later.
		var pid string
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(250 * time.Millisecond) {
			out, err := androidOutput(name, "pidof", "-s", *pkg)
			if pid = strings.TrimSpace(out); err == nil && pid != "" || time.Now().After(deadline) {
				break
			}
		}
		if pid == "" {
			fmt.Fprintf(os.Stderr, "%s: %s is not running (start it with %s android launch %s %s)\n", prog(), *pkg, prog(), name, *pkg)
			return 1
		}
		largs = append([]string{"--pid", pid}, largs...)
	}
	// The shell tells logcat's PID first, so that Ctrl+C can end it: the
	// process of an exec outlives the connection.
	sh := "echo $$; exec logcat"
	for _, a := range largs {
		sh += " '" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	pr, pw := io.Pipe()
	pidc := make(chan string, 1)
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		r := bufio.NewReader(pr)
		line, _ := r.ReadString('\n')
		pidc <- strings.TrimSpace(line)
		io.Copy(os.Stdout, r)
	}()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt)
	defer signal.Stop(sigs)
	go func() {
		<-sigs
		select {
		case pid := <-pidc:
			if _, err := strconv.Atoi(pid); err == nil {
				androidOutput(name, "kill", pid)
			}
		default:
		}
		os.Exit(130)
	}()
	code, err := androidExec(name, []string{"/system/bin/sh", "-c", sh}, nil, pw, os.Stderr)
	pw.Close()
	<-copied
	if err != nil {
		return fail(err)
	}
	return code
}
