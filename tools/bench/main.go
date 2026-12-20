// Command bench measures what the introduction of the documentation compares:
// how long containers take to start, how fast programs run in them, and how
// much memory they take. It runs the same commands through bacon, docker or
// Apple's container, so they can be compared on one machine:
//
//	go run ./tools/bench -cli bacon     -out bacon.json
//	go run ./tools/bench -cli docker    -out docker.json
//	go run ./tools/bench -cli container -out container.json
//
// Run each with nothing else running in the engine. The images are pulled
// first and are not timed. Times are the median of -n runs (wall clock, so
// they include what the CLI and the engine add). The memory is how much less
// the host has available with ten idle containers running than before them
// (on macOS, how much more the processes of this user take, by footprint).
// Send the JSON files (website/content/bench/) to be shown in the docs.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	alpine   = "alpine:3.20"
	postgres = "postgres:17-alpine"
	prefix   = "bacon-bench-"
)

// Result is what -out writes.
type Result struct {
	CLI      string    `json:"cli"`
	Version  string    `json:"version"`
	OS       string    `json:"os"`
	Arch     string    `json:"arch"`
	CPU      string    `json:"cpu"`
	MemoryMB int       `json:"memoryMB"`
	Date     time.Time `json:"date"`
	Runs     int       `json:"runs"`
	Tests    []Test    `json:"tests"`
}

// Test is one measurement: Value in Unit (ms or MB).
type Test struct {
	ID    string    `json:"id"`
	Name  string    `json:"name"`
	Value float64   `json:"value"`
	Unit  string    `json:"unit"`
	All   []float64 `json:"all,omitempty"`
}

var (
	cli     = flag.String("cli", "bacon", "the command to run containers with: bacon, docker or container (Apple's), or a path to one")
	runs    = flag.Int("n", 5, "runs of each timed test")
	out     = flag.String("out", "", "write the results as JSON to this file")
	idle    = flag.Int("idle", 10, "idle containers for the memory test")
	only    = flag.String("only", "", "run only these tests (comma-separated IDs)")
	verbose = flag.Bool("v", false, "print each command")
	pgTmpfs = flag.Bool("pgtmpfs", false, "keep the data of the pgbench tests in memory (--tmpfs on the data directory) rather than in the image's volume")
	pgMemFS = flag.Bool("pgmemfs", false, "run the pgbench server with the label bacon.memfs=true: bacon keeps its writable layer, with the data, in memory (docker and Apple's container ignore the label)")
)

func main() {
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: go run ./tools/bench [flags]\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(1)
	}
}

type test struct {
	id, name string
	fn       func() (Test, error)
}

func run() error {
	cleanup()
	defer cleanup()
	for _, im := range []string{alpine, postgres} {
		fmt.Fprintf(os.Stderr, "pulling %s\n", im)
		if _, err := c("pull", im); err != nil {
			return err
		}
	}
	// The first container also starts bacon serve (or wakes Docker's VM); it is not timed.
	if _, err := c("run", "--rm", alpine, "true"); err != nil {
		return err
	}

	tests := []test{
		{"start", "Start and remove a container (alpine true)", func() (Test, error) {
			return timed("run", "--rm", alpine, "true")
		}},
		{"postgres", "Start PostgreSQL until it accepts connections", startPostgres},
		{"syscalls", "1,000,000 system calls (dd bs=1), start included", func() (Test, error) {
			return timed("run", "--rm", alpine, "dd", "if=/dev/zero", "of=/dev/null", "bs=1", "count=1000000")
		}},
		{"exec", "Run /bin/true 200 times (fork and exec), start included", func() (Test, error) {
			return timed("run", "--rm", alpine, "sh", "-c", `i=0; while [ $i -lt 200 ]; do /bin/true; i=$((i+1)); done`)
		}},
		{"files", "Copy /usr and /lib with tar and remove the copy, start included", func() (Test, error) {
			return timed("run", "--rm", alpine, "sh", "-c", `mkdir /tmp/x && tar -cf - /usr /lib 2>/dev/null | tar -xf - -C /tmp/x && rm -rf /tmp/x`)
		}},
		{"pgbench-init", "pgbench: load 1,000,000 rows (-i -s 10)", pgbenchInit},
		{"pgbench-select", "pgbench: read-only queries, 4 clients (-S), transactions per second", func() (Test, error) {
			return pgbenchTPS("-S")
		}},
		{"pgbench-tpcb", "pgbench: TPC-B-like updates, 4 clients, transactions per second", func() (Test, error) {
			return pgbenchTPS()
		}},
		{"memory", fmt.Sprintf("Host memory taken by %d idle containers", *idle), idleMemory},
	}

	res := Result{
		CLI: *cli, Version: version(), OS: runtime.GOOS, Arch: runtime.GOARCH,
		CPU: cpuName(), MemoryMB: int(totalMemory() >> 20), Date: time.Now().UTC().Truncate(time.Second), Runs: *runs,
	}
	ids := strings.Split(*only, ",")
	for _, t := range tests {
		if *only != "" && !slices.Contains(ids, t.id) {
			continue
		}
		fmt.Fprintf(os.Stderr, "%s ...\n", t.name)
		r, err := t.fn()
		if err != nil {
			return fmt.Errorf("%s: %w", t.id, err)
		}
		r.ID, r.Name = t.id, t.name
		res.Tests = append(res.Tests, r)
		fmt.Fprintf(os.Stderr, "  %s\n", format(r))
	}

	fmt.Printf("%s %s on %s/%s, %s, %d MB\n\n", res.CLI, res.Version, res.OS, res.Arch, res.CPU, res.MemoryMB)
	fmt.Println("| Test | Result |\n|---|---|")
	for _, t := range res.Tests {
		fmt.Printf("| %s | %s |\n", t.Name, format(t))
	}
	if *out != "" {
		b, _ := json.MarshalIndent(res, "", "  ")
		return os.WriteFile(*out, append(b, '\n'), 0o644)
	}
	return nil
}

func format(t Test) string {
	if t.Unit == "ms" && t.Value >= 1000 {
		return fmt.Sprintf("%.2f s", t.Value/1000)
	}
	return fmt.Sprintf("%.0f %s", t.Value, t.Unit)
}

// c runs the CLI and returns its output.
func c(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if *verbose {
		fmt.Fprintln(os.Stderr, "+", *cli, strings.Join(args, " "))
	}
	if apple() {
		args = appleArgs(args)
	}
	cmd := exec.CommandContext(ctx, *cli, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s %s: %w\n%s", *cli, strings.Join(args, " "), err, stderr.String())
	}
	return stdout.String(), nil
}

// timed runs the CLI -n times and gives the median.
func timed(args ...string) (Test, error) {
	var all []float64
	for range *runs {
		start := time.Now()
		if _, err := c(args...); err != nil {
			return Test{}, err
		}
		all = append(all, ms(time.Since(start)))
	}
	return Test{Value: median(all), Unit: "ms", All: all}, nil
}

func startPostgres() (Test, error) {
	var all []float64
	for i := range *runs {
		name := fmt.Sprintf("%spg%d", prefix, i)
		start := time.Now()
		if err := runPostgres(name); err != nil {
			return Test{}, err
		}
		all = append(all, ms(time.Since(start)))
		c("rm", "-f", "-v", name) // and the volume that the image declares for its data
	}
	return Test{Value: median(all), Unit: "ms", All: all}, nil
}

// runPostgres starts a PostgreSQL container and waits until it accepts
// connections.
func runPostgres(name string, opts ...string) error {
	start := time.Now()
	args := append([]string{"run", "-d", "--name", name, "-e", "POSTGRES_PASSWORD=bench"}, opts...)
	if _, err := c(append(args, postgres)...); err != nil {
		return err
	}
	// Over TCP: the server that initdb starts first listens only on its socket.
	for {
		if _, err := c("exec", name, "pg_isready", "-q", "-h", "127.0.0.1", "-U", "postgres"); err == nil {
			return nil
		}
		if time.Since(start) > 3*time.Minute {
			return errors.New("postgres did not become ready in 3 minutes")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// pgbenchServer is the container that the pgbench tests share, started by
// the first of them. The client runs in it too, over the Unix socket: the
// test is the database, not how each CLI forwards ports.
var pgbenchServer string

// startPgbench starts the server and loads the tables once, untimed.
func startPgbench() error {
	if pgbenchServer != "" {
		return nil
	}
	name := prefix + "pgbench"
	var opts []string
	if *pgTmpfs {
		opts = []string{"--tmpfs", "/var/lib/postgresql/data"}
		if apple() {
			// Its VM has 1 GB by default, and the tmpfs is part of it: the
			// tables and the write-ahead log, which grows to max_wal_size
			// (1 GB) between checkpoints, do not fit in less than 4 GB.
			opts = append(opts, "-m", "4G")
		}
	}
	if *pgMemFS {
		opts = append(opts, "-l", "bacon.memfs=true")
	}
	if err := runPostgres(name, opts...); err != nil {
		return err
	}
	pgbenchServer = name
	_, err := pgbench("-i", "-q", "-s", "10")
	return err
}

func pgbench(args ...string) (string, error) {
	return c(append([]string{"exec", pgbenchServer, "pgbench", "-U", "postgres"}, append(args, "postgres")...)...)
}

// pgbenchInit times loading the tables again (they are dropped first).
func pgbenchInit() (Test, error) {
	if err := startPgbench(); err != nil {
		return Test{}, err
	}
	var all []float64
	for range *runs {
		start := time.Now()
		if _, err := pgbench("-i", "-q", "-s", "10"); err != nil {
			return Test{}, err
		}
		all = append(all, ms(time.Since(start)))
	}
	return Test{Value: median(all), Unit: "ms", All: all}, nil
}

var tpsLine = regexp.MustCompile(`tps = ([0-9.]+) \(without initial connection time\)`)

// pgbenchTPS runs pgbench for 10 seconds with 4 clients and the given
// arguments, and reports transactions per second (more is better).
func pgbenchTPS(args ...string) (Test, error) {
	if err := startPgbench(); err != nil {
		return Test{}, err
	}
	var all []float64
	for range *runs {
		out, err := pgbench(append([]string{"-c", "4", "-j", "4", "-T", "10"}, args...)...)
		if err != nil {
			return Test{}, err
		}
		m := tpsLine.FindStringSubmatch(out)
		if m == nil {
			return Test{}, fmt.Errorf("no tps in the output of pgbench:\n%s", out)
		}
		v, _ := strconv.ParseFloat(m[1], 64)
		all = append(all, v)
	}
	return Test{Value: median(all), Unit: "tps", All: all}, nil
}

func idleMemory() (Test, error) {
	settle := func() uint64 {
		time.Sleep(5 * time.Second)
		return memoryInUse()
	}
	before := settle()
	for i := range *idle {
		if _, err := c("run", "-d", "--name", fmt.Sprintf("%sidle%d", prefix, i), alpine, "sleep", "3600"); err != nil {
			return Test{}, err
		}
	}
	after := settle()
	for i := range *idle {
		c("rm", "-f", "-v", fmt.Sprintf("%sidle%d", prefix, i))
	}
	mb := (float64(after) - float64(before)) / (1 << 20)
	return Test{Value: max(mb, 0), Unit: "MB"}, nil
}

// cleanup removes containers that an interrupted run left.
// apple reports whether -cli is Apple's container, whose commands differ
// from docker's in a few places (appleArgs).
func apple() bool { return filepath.Base(*cli) == "container" }

// appleArgs turns the docker commands of the tests into those of Apple's
// container: run and exec are alike.
func appleArgs(args []string) []string {
	switch args[0] {
	case "pull":
		// Without a platform it fetches and unpacks every one of the image.
		return append([]string{"image", "pull", "--platform", "linux/" + runtime.GOARCH}, args[1:]...)
	case "ps":
		return []string{"ls", "-a", "-q"} // no filter: cleanup picks the names out
	case "rm":
		return slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == "-v" })
	}
	return args
}

func cleanup() {
	outp, err := c("ps", "-a", "-q", "--filter", "name="+prefix)
	if err != nil {
		return
	}
	ids := strings.Fields(outp)
	if apple() { // the IDs are the names
		ids = slices.DeleteFunc(ids, func(id string) bool { return !strings.HasPrefix(id, prefix) })
	}
	if len(ids) > 0 {
		c(append([]string{"rm", "-f", "-v"}, ids...)...)
	}
}

func version() string {
	if v, err := c("version", "--format", "{{.Server.Version}}"); err == nil && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	v, _ := c("--version")
	return strings.TrimSpace(v)
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func median(v []float64) float64 {
	s := slices.Clone(v)
	slices.Sort(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

func cpuFallback() string { return runtime.GOARCH }
