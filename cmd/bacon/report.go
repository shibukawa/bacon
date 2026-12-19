package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/shibukawa/hwmediacodec"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/video"
	"github.com/shibukawa/bacon/internal/vm"
)

// bacon report (or bacon --report) prints what a bug report needs: the
// system, whether its hypervisor can be used, which backend bacon picks and
// whether it works, and whether what bacon needs beside itself is there. The
// output is Markdown, to paste into an issue as it is, or JSON with --json.

// hostReport is what the system-specific part finds (report_*.go).
type hostReport struct {
	OS          string   `json:"os"`
	Kernel      string   `json:"kernel,omitempty"`
	CPU         string   `json:"cpu,omitempty"`
	CPUs        int      `json:"cpus"`               // logical
	CPUFlags    []string `json:"cpuFlags,omitempty"` // the ones that matter to bacon
	MemTotal    uint64   `json:"memTotal,omitempty"` // bytes, 0 if unknown
	MemFree     uint64   `json:"memAvailable,omitempty"`
	Virtualized string   `json:"virtualized,omitempty"` // the host itself runs in a VM: "yes", "no" or ""
	Hypervisor  kvs      `json:"hypervisor,omitempty"`  // details of the hypervisor's interface
	Components  kvs      `json:"-"`                     // what bacon loads or runs beside itself
}

type kv struct{ K, V string }

// kvs keeps its order in Markdown and is an object in JSON.
type kvs []kv

func (l kvs) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, x := range l {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(x.K)
		v, _ := json.Marshal(x.V)
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

type backendResult struct {
	Name   string `json:"name"`
	Usable bool   `json:"usable"`
	Error  string `json:"error,omitempty"`
}

type report struct {
	Bacon struct {
		Version    string `json:"version"`
		Commit     string `json:"commit"`
		OS         string `json:"os"`
		Arch       string `json:"arch"`
		Go         string `json:"go"`
		Executable string `json:"executable"`
		Home       string `json:"home"`
		BackendEnv string `json:"backendEnv,omitempty"` // BACON_BACKEND
	} `json:"bacon"`
	Host     hostReport      `json:"host"`
	Backends []backendResult `json:"backends"`
	// Selected is the backend bacon serve would use, "" if none works;
	// SelectedError says why.
	Selected      string `json:"selected"`
	SelectedError string `json:"selectedError,omitempty"`
	Components    kvs    `json:"components"`
}

func cmdReport(args []string) int {
	fs := newFlags("report")
	asJSON := fs.Bool("json", false, "print JSON instead of Markdown")
	parseFlags(fs, "report", args, "[--json]")
	r := gatherReport()
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.Encode(r)
	} else {
		r.markdown(os.Stdout)
	}
	if r.Selected == "" {
		return 1
	}
	return 0
}

func gatherReport() *report {
	var r report
	root := image.DefaultRoot()
	b := &r.Bacon
	b.Version, b.Commit = api.Version, api.Commit()
	b.OS, b.Arch, b.Go = runtime.GOOS, runtime.GOARCH, runtime.Version()
	b.Executable, _ = os.Executable()
	b.Home = root
	b.BackendEnv = os.Getenv("BACON_BACKEND")

	r.Host = host(root)
	r.Host.CPUs = runtime.NumCPU()

	// Each backend is tried by creating a small machine with it, which is
	// what tells whether it can run guest code here.
	for _, p := range vm.ProbeBackends() {
		br := backendResult{Name: p.Backend, Usable: p.Err == nil}
		if p.Err != nil {
			br.Error = oneLine(p.Err.Error())
		}
		r.Backends = append(r.Backends, br)
	}
	if s, err := vm.Selected(); err != nil {
		r.SelectedError = oneLine(err.Error())
	} else {
		r.Selected = s
	}

	cli := dockerCLI()
	if cli == "" {
		cli = "not installed (bacon install docker-cli)"
	}
	r.Components = kvs{{"docker CLI", cli}}
	if e := runningEngine(root); e != nil {
		r.Components = append(r.Components, kv{"bacon serve", fmt.Sprintf("running, %s (%s), pid %d, %s", e.Version, e.Commit, e.PID, e.Host)})
	} else {
		r.Components = append(r.Components, kv{"bacon serve", "not running"})
	}
	r.Components = append(r.Components, r.Host.Components...)
	r.Components = append(r.Components,
		kv{"Hardware decode", codecs(video.Hardware(hwmediacodec.Decode))},
		kv{"Hardware encode", codecs(video.Hardware(hwmediacodec.Encode))},
	)
	return &r
}

func (r *report) markdown(w io.Writer) {
	b := r.Bacon
	fmt.Fprintln(w, "## bacon")
	table(w, kvs{
		{"Version", fmt.Sprintf("%s (%s)", b.Version, b.Commit)},
		{"Build", fmt.Sprintf("%s/%s, %s", b.OS, b.Arch, b.Go)},
		{"Executable", b.Executable},
		{"BACON_HOME", b.Home},
		{"BACON_BACKEND", orNone(b.BackendEnv)},
	})

	h := r.Host
	fmt.Fprintln(w, "\n## Host")
	cpu := h.CPU
	if cpu == "" {
		cpu = "unknown"
	}
	cpu += fmt.Sprintf(" (%d logical CPUs)", h.CPUs)
	rows := kvs{{"OS", orNone(h.OS)}, {"Kernel", orNone(h.Kernel)}, {"CPU", cpu}}
	if len(h.CPUFlags) > 0 {
		rows = append(rows, kv{"CPU features", strings.Join(h.CPUFlags, " ")})
	}
	mem := "unknown"
	if h.MemTotal > 0 {
		mem = gib(h.MemTotal) + " total"
		if h.MemFree > 0 {
			mem += ", " + gib(h.MemFree) + " available"
		}
	}
	rows = append(rows, kv{"Memory", mem})
	if h.Virtualized != "" {
		rows = append(rows, kv{"Runs in a VM", h.Virtualized})
	}
	table(w, rows)

	fmt.Fprintln(w, "\n## Hypervisor")
	if len(h.Hypervisor) > 0 {
		table(w, h.Hypervisor)
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w, "| Backend | Usable |\n|---|---|")
	for _, br := range r.Backends {
		u := "yes"
		if !br.Usable {
			u = "no: " + br.Error
		}
		fmt.Fprintf(w, "| %s | %s |\n", br.Name, strings.ReplaceAll(u, "|", `\|`))
	}
	if r.Selected == "" {
		fmt.Fprintf(w, "\n**Selected: none** — bacon cannot run containers here: %s\n", r.SelectedError)
	} else {
		fmt.Fprintf(w, "\n**Selected: %s**\n", r.Selected)
	}

	fmt.Fprintln(w, "\n## Components")
	table(w, r.Components)
}

func table(w io.Writer, rows kvs) {
	fmt.Fprintln(w, "| | |\n|---|---|")
	for _, r := range rows {
		fmt.Fprintf(w, "| %s | %s |\n", r.K, strings.ReplaceAll(oneLine(r.V), "|", `\|`))
	}
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func orNone(s string) string {
	if s == "" {
		return "(not set)"
	}
	return s
}

func gib(b uint64) string { return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30)) }

func codecs(c []hwmediacodec.Codec) string {
	if len(c) == 0 {
		return "none"
	}
	s := make([]string, len(c))
	for i, x := range c {
		s[i] = fmt.Sprint(x)
	}
	return strings.Join(s, ", ")
}

// fileState says whether a file that bacon needs is there.
func fileState(p string) string {
	if p == "" {
		return "not found"
	}
	if _, err := os.Stat(p); err != nil {
		return "not found: " + p
	}
	return p
}

// existingParent returns p, or the nearest directory above it that exists.
func existingParent(p string) string {
	for {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		q := filepath.Dir(p)
		if q == p {
			return p
		}
		p = q
	}
}
