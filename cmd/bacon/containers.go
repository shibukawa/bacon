package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/image"
)

// The commands of docker for containers that bacon runs itself.

// container is an entry of GET /containers/json.
type containerEntry struct {
	ID      string `json:"Id"`
	Names   []string
	Image   string
	Command string
	Created int64
	State   string
	Status  string
	Ports   []struct {
		IP          string
		PrivatePort int
		PublicPort  int
		Type        string
	}
}

func cmdPs(args []string) int {
	fs := newFlags("ps")
	all := fs.BoolP("all", "a", false, "show all containers (default shows just running)")
	quiet := fs.BoolP("quiet", "q", false, "only display container IDs")
	noTrunc := fs.Bool("no-trunc", false, "don't truncate output")
	filters := fs.StringArrayP("filter", "f", nil, "filter output based on conditions (label=K=V, name=N, status=S, ...)")
	parseFlags(fs, "ps", args, "[OPTIONS]")
	if fs.NArg() != 0 {
		return delegate(append([]string{"ps"}, args...))
	}
	// Without bacon serve nothing runs; stopped containers need it, though.
	var e *engine
	if *all || len(*filters) > 0 {
		e = mustEngine()
	} else {
		e = runningEngine(image.DefaultRoot())
	}
	var list []containerEntry
	if e != nil {
		q := url.Values{}
		if *all {
			q.Set("all", "1")
		}
		if len(*filters) > 0 {
			f := map[string][]string{}
			for _, kv := range *filters {
				k, v, _ := strings.Cut(kv, "=")
				f[k] = append(f[k], v)
			}
			b, _ := json.Marshal(f)
			q.Set("filters", string(b))
		}
		if err := e.do("GET", "/containers/json?"+q.Encode(), nil, &list); err != nil {
			return fail(err)
		}
	}
	if *quiet {
		for _, c := range list {
			fmt.Println(shortID(c.ID, *noTrunc))
		}
		return 0
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 8, 3, ' ', 0)
	fmt.Fprintln(tw, "CONTAINER ID\tIMAGE\tCOMMAND\tCREATED\tSTATUS\tPORTS\tNAMES")
	for _, c := range list {
		cmd := c.Command
		if !*noTrunc && len(cmd) > 20 {
			cmd = cmd[:19] + "…"
		}
		var names []string
		for _, n := range c.Names {
			names = append(names, strings.TrimPrefix(n, "/"))
		}
		fmt.Fprintf(tw, "%s\t%s\t%q\t%s\t%s\t%s\t%s\n", shortID(c.ID, *noTrunc), c.Image, cmd,
			ago(time.Unix(c.Created, 0)), c.Status, formatPorts(c), strings.Join(names, ","))
	}
	tw.Flush()
	return 0
}

func shortID(id string, full bool) string {
	if !full && len(id) > 12 {
		return id[:12]
	}
	return id
}

// ago says how long ago t was, like docker ps.
func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Second:
		return "Less than a second ago"
	case d < time.Minute:
		return plural(int(d/time.Second), "second") + " ago"
	case d < time.Hour:
		return plural(int(d/time.Minute), "minute") + " ago"
	case d < 48*time.Hour:
		return plural(int(d/time.Hour), "hour") + " ago"
	case d < 14*24*time.Hour:
		return plural(int(d/(24*time.Hour)), "day") + " ago"
	case d < 60*24*time.Hour:
		return plural(int(d/(7*24*time.Hour)), "week") + " ago"
	case d < 2*365*24*time.Hour:
		return plural(int(d/(30*24*time.Hour)), "month") + " ago"
	}
	return plural(int(d/(365*24*time.Hour)), "year") + " ago"
}

func plural(n int, unit string) string {
	if n == 1 {
		if unit == "hour" {
			return "About an hour"
		}
		return "1 " + unit
	}
	return strconv.Itoa(n) + " " + unit + "s"
}

func formatPorts(c containerEntry) string {
	var out []string
	for _, p := range c.Ports {
		if p.PublicPort == 0 {
			out = append(out, fmt.Sprintf("%d/%s", p.PrivatePort, p.Type))
			continue
		}
		out = append(out, fmt.Sprintf("%s:%d->%d/%s", p.IP, p.PublicPort, p.PrivatePort, p.Type))
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

// eachContainer runs a request for each container that args name, prints
// the name on success like docker, and returns docker's exit code.
func eachContainer(cmd string, args []string, synopsis string, define func(fs flagSet), request func(e *engine, id string) error) int {
	fs := newFlags(cmd)
	define(fs)
	parseFlags(fs, cmd, args, synopsis)
	if fs.NArg() == 0 {
		fmt.Fprintf(os.Stderr, "%s %s requires at least 1 argument.\nSee '%s %s --help'.\n", prog(), cmd, prog(), cmd)
		return 1
	}
	e := mustEngine()
	code := 0
	for _, id := range fs.Args() {
		if err := request(e, id); err != nil {
			fail(err)
			code = 1
			continue
		}
		fmt.Println(id)
	}
	return code
}

func cmdStop(args []string) int {
	var timeout int
	var signal string
	return eachContainer("stop", args, "[OPTIONS] CONTAINER [CONTAINER...]", func(fs flagSet) {
		fs.IntVarP(&timeout, "timeout", "t", -1, "seconds to wait before killing the container")
		fs.StringVarP(&signal, "signal", "s", "", "signal to send to the container")
	}, func(e *engine, id string) error {
		q := url.Values{}
		if timeout >= 0 {
			q.Set("t", strconv.Itoa(timeout))
		}
		if signal != "" {
			q.Set("signal", signal)
		}
		return e.do("POST", "/containers/"+url.PathEscape(id)+"/stop?"+q.Encode(), nil, nil)
	})
}

func cmdRestart(args []string) int {
	var timeout int
	return eachContainer("restart", args, "[OPTIONS] CONTAINER [CONTAINER...]", func(fs flagSet) {
		fs.IntVarP(&timeout, "timeout", "t", -1, "seconds to wait before killing the container")
	}, func(e *engine, id string) error {
		q := url.Values{}
		if timeout >= 0 {
			q.Set("t", strconv.Itoa(timeout))
		}
		return e.do("POST", "/containers/"+url.PathEscape(id)+"/restart?"+q.Encode(), nil, nil)
	})
}

func cmdKill(args []string) int {
	var signal string
	return eachContainer("kill", args, "[OPTIONS] CONTAINER [CONTAINER...]", func(fs flagSet) {
		fs.StringVarP(&signal, "signal", "s", "", "signal to send to the container")
	}, func(e *engine, id string) error {
		return e.do("POST", "/containers/"+url.PathEscape(id)+"/kill?signal="+url.QueryEscape(signal), nil, nil)
	})
}

func cmdRm(args []string) int {
	var force, volumes bool
	return eachContainer("rm", args, "[OPTIONS] CONTAINER [CONTAINER...]", func(fs flagSet) {
		fs.BoolVarP(&force, "force", "f", false, "force the removal of a running container")
		fs.BoolVarP(&volumes, "volumes", "v", false, "remove anonymous volumes of the container")
	}, func(e *engine, id string) error {
		return e.do("DELETE", "/containers/"+url.PathEscape(id)+"?force="+bool01(force)+"&v="+bool01(volumes), nil, nil)
	})
}

// cmdStart starts containers; with -a it connects to one like run.
func cmdStart(args []string) int {
	fs := newFlags("start")
	attach := fs.BoolP("attach", "a", false, "attach stdout/stderr and forward signals")
	interactive := fs.BoolP("interactive", "i", false, "attach the container's stdin")
	parseFlags(fs, "start", args, "[OPTIONS] CONTAINER [CONTAINER...]")
	if fs.NArg() == 0 {
		fmt.Fprintf(os.Stderr, "%s start requires at least 1 argument.\n", prog())
		return 1
	}
	e := mustEngine()
	if *attach || *interactive {
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "you cannot start and attach multiple containers at once")
			return 1
		}
		var c struct {
			ID     string `json:"Id"`
			Config struct{ Tty, OpenStdin bool }
		}
		if err := e.do("GET", "/containers/"+url.PathEscape(fs.Arg(0))+"/json", nil, &c); err != nil {
			return fail(err)
		}
		return e.runContainer(c.ID, &runOptions{tty: c.Config.Tty, interactive: *interactive && c.Config.OpenStdin})
	}
	code := 0
	for _, id := range fs.Args() {
		if err := e.do("POST", "/containers/"+url.PathEscape(id)+"/start", nil, nil); err != nil {
			fail(err)
			code = 1
			continue
		}
		fmt.Println(id)
	}
	return code
}

func cmdLogs(args []string) int {
	fs := newFlags("logs")
	follow := fs.BoolP("follow", "f", false, "follow log output")
	timestamps := fs.BoolP("timestamps", "t", false, "show timestamps")
	tail := fs.StringP("tail", "n", "all", "number of lines to show from the end of the logs")
	since := fs.String("since", "", "show logs since a time (2013-01-02T13:23:37Z) or for a duration (42m)")
	until := fs.String("until", "", "show logs before a time or a duration ago")
	parseFlags(fs, "logs", args, "[OPTIONS] CONTAINER")
	if fs.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "%s logs requires exactly 1 argument.\n", prog())
		return 1
	}
	e := mustEngine()
	id := url.PathEscape(fs.Arg(0))
	var c struct{ Config struct{ Tty bool } }
	if err := e.do("GET", "/containers/"+id+"/json", nil, &c); err != nil {
		return fail(err)
	}
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {*tail}}
	if *follow {
		q.Set("follow", "1")
	}
	if *timestamps {
		q.Set("timestamps", "1")
	}
	for k, v := range map[string]string{"since": *since, "until": *until} {
		if v == "" {
			continue
		}
		if d, err := time.ParseDuration(v); err == nil {
			v = strconv.FormatInt(time.Now().Add(-d).Unix(), 10)
		} else if t, err := time.Parse(time.RFC3339, v); err == nil {
			v = strconv.FormatInt(t.Unix(), 10)
		}
		q.Set(k, v)
	}
	res, err := e.request("GET", "/containers/"+id+"/logs?"+q.Encode(), nil)
	if err != nil {
		return fail(err)
	}
	defer res.Body.Close()
	copyOutput(res.Body, c.Config.Tty)
	return 0
}

func cmdExec(args []string) int {
	fs := newFlags("exec")
	detach := fs.BoolP("detach", "d", false, "run the command in the background")
	interactive := fs.BoolP("interactive", "i", false, "keep stdin open")
	tty := fs.BoolP("tty", "t", false, "allocate a pseudo-TTY")
	env := fs.StringArrayP("env", "e", nil, "set an environment variable")
	envFile := fs.StringArray("env-file", nil, "read environment variables from a file")
	workdir := fs.StringP("workdir", "w", "", "working directory")
	user := fs.StringP("user", "u", "", "user[:group]")
	privileged := fs.Bool("privileged", false, "give all capabilities to the command")
	parseFlags(fs, "exec", args, "[OPTIONS] CONTAINER COMMAND [ARG...]")
	if fs.NArg() < 2 {
		fmt.Fprintf(os.Stderr, "%s exec requires at least 2 arguments.\nSee '%s exec --help'.\n", prog(), prog())
		return 1
	}
	if *tty && *interactive && !term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprintln(os.Stderr, "the input device is not a TTY")
		return 1
	}
	cfg := api.ExecConfig{
		AttachStdin: *interactive, AttachStdout: !*detach, AttachStderr: !*detach, Tty: *tty,
		Cmd: fs.Args()[1:], WorkingDir: *workdir, User: *user, Privileged: *privileged,
	}
	for _, f := range *envFile {
		vars, err := readEnvFile(f)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", prog(), err)
			return 1
		}
		cfg.Env = append(cfg.Env, vars...)
	}
	cfg.Env = append(cfg.Env, resolveEnv(*env)...)
	if r, c, ok := terminalSize(); ok && *tty {
		cfg.ConsoleSize = &[2]uint{r, c}
	}
	e := mustEngine()
	var created struct{ Id string }
	if err := e.do("POST", "/containers/"+url.PathEscape(fs.Arg(0))+"/exec", cfg, &created); err != nil {
		return fail(err)
	}
	start := map[string]any{"Detach": *detach, "Tty": *tty, "ConsoleSize": cfg.ConsoleSize}
	if *detach {
		if err := e.do("POST", "/exec/"+created.Id+"/start", start, nil); err != nil {
			return fail(err)
		}
		return 0
	}
	conn, br, err := e.hijack("POST", "/exec/"+created.Id+"/start", start)
	if err != nil {
		return fail(err)
	}
	defer conn.Close()
	restore := func() {}
	if *tty && *interactive {
		restore = rawTerminal()
	}
	done := make(chan struct{})
	if *tty {
		go e.followSize("/exec/"+created.Id+"/resize", done)
	}
	if *interactive {
		go copyInput(conn)
	}
	copyOutput(br, *tty)
	close(done)
	restore()
	var st struct{ ExitCode int }
	if err := e.do("GET", "/exec/"+created.Id+"/json", nil, &st); err != nil {
		return fail(err)
	}
	return st.ExitCode
}

// cmdImages lists the images from the store, which needs no bacon serve.
func cmdImages(args []string) int {
	fs := newFlags("images")
	quiet := fs.BoolP("quiet", "q", false, "only show image IDs")
	noTrunc := fs.Bool("no-trunc", false, "don't truncate output")
	parseFlags(fs, "images", args, "[OPTIONS] [REPOSITORY[:TAG]]")
	if fs.NArg() > 1 {
		return delegate(append([]string{"images"}, args...))
	}
	s := openStore()
	ims, err := s.Visible()
	if err != nil {
		fmt.Fprintln(os.Stderr, prog()+":", err)
		return 1
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 8, 3, ' ', 0)
	if !*quiet {
		fmt.Fprintln(tw, "REPOSITORY\tTAG\tIMAGE ID\tCREATED\tSIZE")
	}
	for _, im := range ims {
		id := strings.TrimPrefix(im.ID, "sha256:")
		if *noTrunc {
			id = im.ID
		} else if len(id) > 12 {
			id = id[:12]
		}
		if *quiet {
			fmt.Println(id)
			continue
		}
		names := im.Names
		if len(names) == 0 {
			names = []string{"<none>:<none>"}
		}
		for _, n := range names {
			short := image.ShortName(n)
			if fs.NArg() == 1 && short != fs.Arg(0) && !strings.HasPrefix(short, fs.Arg(0)+":") {
				continue
			}
			repo, tag := short, "<none>"
			if i := strings.LastIndex(short, ":"); i > strings.LastIndex(short, "/") {
				repo, tag = short[:i], short[i+1:]
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", repo, tag, id, ago(im.Created), humanSize(im.Size))
		}
	}
	tw.Flush()
	return 0
}

func humanSize(n int64) string {
	switch {
	case n >= 1e9:
		return fmt.Sprintf("%.3gGB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.3gMB", float64(n)/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.3gkB", float64(n)/1e3)
	}
	return fmt.Sprintf("%dB", n)
}

func cmdPull(args []string) int {
	if dockerCLI() != "" {
		return delegate(append([]string{"pull"}, args...))
	}
	fs := newFlags("pull")
	platform := fs.String("platform", "", "platform of the image")
	parseFlags(fs, "pull", args, "[OPTIONS] NAME[:TAG|@DIGEST]")
	if fs.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "%s pull requires exactly 1 argument.\n", prog())
		return 1
	}
	if err := mustEngine().pull(fs.Arg(0), *platform); err != nil {
		return fail(err)
	}
	return 0
}
