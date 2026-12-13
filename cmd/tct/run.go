//go:build windows

package main

import (
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/shibukawa/tct/internal/container"
	"github.com/shibukawa/tct/internal/image"
	"github.com/shibukawa/tct/internal/procname"
)

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func openStore() *image.Store {
	s, err := image.Open(image.DefaultRoot())
	if err != nil {
		fmt.Fprintln(os.Stderr, "tct:", err)
		os.Exit(1)
	}
	return s
}

func printProgress(id, status string, cur, total int64) {
	if status == "Downloading" {
		fmt.Fprintf(os.Stderr, "\r%s: Downloading %6.1f/%6.1f MB", id, float64(cur)/1e6, float64(total)/1e6)
		return
	}
	fmt.Fprintf(os.Stderr, "\r%s: %-40s\n", id, status)
}

func cmdPull(args []string) int {
	if len(args) != 1 {
		usage()
	}
	s := openStore()
	im, err := s.Pull(args[0], printProgress)
	if err != nil {
		fmt.Fprintln(os.Stderr, "tct: pull:", err)
		return 1
	}
	fmt.Printf("Digest: %s\nStatus: Downloaded image for %s\n", im.Digest, image.NormalizeName(args[0]))
	return 0
}

func cmdImages(args []string) int {
	s := openStore()
	ims, err := s.Visible()
	if err != nil {
		fmt.Fprintln(os.Stderr, "tct:", err)
		return 1
	}
	fmt.Printf("%-40s %-12s %-14s %s\n", "REPOSITORY:TAG", "IMAGE ID", "SIZE", "PULLED")
	for _, im := range ims {
		names := im.Names
		if len(names) == 0 {
			names = []string{"<none>"}
		}
		for _, n := range names {
			fmt.Printf("%-40s %-12s %-14s %s\n", image.ShortName(n), strings.TrimPrefix(im.ID, "sha256:")[:12],
				fmt.Sprintf("%.1fMB", float64(im.Size)/1e6), im.Created.Format(time.DateTime))
		}
	}
	return 0
}

func newID() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func cmdRun(args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	interactive := fs.Bool("i", false, "keep stdin open")
	tty := fs.Bool("t", false, "allocate a pseudo-TTY")
	it := fs.Bool("it", false, "-i -t")
	rm := fs.Bool("rm", false, "remove the container when it exits")
	memfs := fs.Bool("memfs", false, "keep the writable layer in memory; discard all changes on exit")
	strace := fs.Bool("strace", false, "trace system calls")
	workdir := fs.String("w", "", "working directory")
	user := fs.String("u", "", "user[:group]")
	hostname := fs.String("h", "", "hostname")
	entry := fs.String("entrypoint", "\x00", "override the entrypoint")
	mem := fs.Int("m", 2048, "memory in MB")
	gpus := fs.String("gpus", "", "expose the host GPUs: all (experimental)")
	var envs, vols, hosts, ports, devices multiFlag
	fs.Var(&ports, "p", "publish HOSTPORT:CONTAINERPORT (binds 127.0.0.1)")
	fs.Var(&envs, "e", "set environment variable")
	fs.Var(&vols, "v", "bind mount HOST:CONTAINER[:ro]")
	fs.Var(&devices, "device", "add a device: /dev/snd (sound and microphone), /dev/snd/pcmC0D0p (sound only), /dev/video10 (hardware video decoder and encoder)")
	fs.Var(&hosts, "add-host", "add host:ip to /etc/hosts")
	fs.Parse(args)
	if fs.NArg() < 1 {
		usage()
	}
	if *it {
		*interactive, *tty = true, true
	}
	store := openStore()
	ref := fs.Arg(0)
	im, err := store.Lookup(ref)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Unable to find image '%s' locally\n", ref)
		im, err = store.Pull(ref, printProgress)
		if err != nil {
			fmt.Fprintln(os.Stderr, "tct: pull:", err)
			return 125
		}
	}
	if !procname.Named() {
		if code, ok := runNamed(store.Root, procname.ForImage(ref, im.Names)); ok {
			return code
		}
	}
	spec := container.Spec{
		Image: im, ImageName: ref, Cmd: fs.Args()[1:], Env: envs, WorkingDir: *workdir, User: *user,
		Hostname: *hostname, TTY: *tty, ExtraHosts: hosts, RAM: uint64(*mem) << 20,
		MemFS:  *memfs,
		Stdout: os.Stdout, Stderr: os.Stderr,
	}
	if *entry != "\x00" {
		spec.EntrypointSet = true
		if *entry != "" {
			spec.Entrypoint = []string{*entry}
		}
	}
	spec.Publish = map[uint16]string{}
	for _, p := range ports {
		hp, cp, ok := strings.Cut(p, ":")
		if !ok {
			hp, cp = p, p
		}
		host := "127.0.0.1:" + hp
		if i := strings.LastIndex(p, ":"); strings.Count(p, ":") == 2 {
			host, cp = p[:i], p[i+1:]
		}
		n, err := strconv.Atoi(strings.TrimSuffix(cp, "/tcp"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "tct: bad -p", p)
			return 125
		}
		spec.Publish[uint16(n)] = host
	}
	for _, v := range vols {
		b, err := parseVolume(v)
		if err != nil {
			fmt.Fprintln(os.Stderr, "tct:", err)
			return 125
		}
		spec.Binds = append(spec.Binds, b)
	}
	if *gpus != "" {
		if *gpus != "all" {
			fmt.Fprintln(os.Stderr, "tct: --gpus supports only \"all\"")
			return 125
		}
		addGPU(&spec)
	}
	for _, d := range devices {
		if err := spec.AddDevice(d); err != nil {
			fmt.Fprintln(os.Stderr, "tct:", err)
			return 125
		}
	}
	if *strace {
		spec.Trace = os.Stderr
	}
	if *interactive {
		spec.Stdin = os.Stdin
	}
	var restore func()
	if *tty {
		fd := int(os.Stdin.Fd())
		if term.IsTerminal(fd) && *interactive {
			if st, err := term.MakeRaw(fd); err == nil {
				restore = func() { term.Restore(fd, st) }
			}
		}
		w, h, err := term.GetSize(int(os.Stdout.Fd()))
		if err != nil {
			w, h = 80, 24
		}
		spec.Cols, spec.Rows = uint16(w), uint16(h)
		enableVTOutput()
	}
	id := newID()
	c, err := container.Create(store, id, spec)
	if err != nil {
		if restore != nil {
			restore()
		}
		fmt.Fprintln(os.Stderr, "tct:", err)
		return 125
	}
	defer c.Close()
	if *rm {
		defer c.Remove()
	}
	if err := c.Start(); err != nil {
		c.Remove()
		if restore != nil {
			restore()
		}
		fmt.Fprintln(os.Stderr, "tct:", err)
		return 127
	}
	// Forward Ctrl-C (non-tty mode) and terminal resizes.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt)
	go func() {
		for range sigs {
			c.K.Signal(1, 2)
		}
	}()
	if c.TTY != nil {
		go func() {
			for {
				time.Sleep(250 * time.Millisecond)
				w, h, err := term.GetSize(int(os.Stdout.Fd()))
				if err == nil {
					c.TTY.Resize(uint16(h), uint16(w))
				}
			}
		}()
	}
	code := c.Wait()
	if restore != nil {
		restore()
	}
	if os.Getenv("TCT_DEBUG") != "" && c.M != nil {
		uniq, saved := c.M.Mem.ImageStats()
		fmt.Fprintf(os.Stderr, "tct: image page cache: %d unique pages, %d copies avoided (%.1f MiB saved)\n",
			uniq, saved, float64(saved)*4096/(1<<20))
		hits, loads := c.M.Mem.SharedStats()
		fmt.Fprintf(os.Stderr, "tct: shared page cache: %d pages loaded, %d reused from it\n", loads, hits)
	}
	return code
}

func parseVolume(v string) (container.Bind, error) {
	// HOST may contain a drive letter (C:\x:/y).
	var b container.Bind
	if strings.HasSuffix(v, ":ro") {
		b.ReadOnly = true
		v = strings.TrimSuffix(v, ":ro")
	} else {
		v = strings.TrimSuffix(v, ":rw")
	}
	i := strings.LastIndex(v, ":/")
	if i <= 0 {
		return b, fmt.Errorf("invalid volume %q (want HOST:/container/path)", v)
	}
	b.Host, b.Guest = v[:i], v[i+1:]
	return b, nil
}

// addGPU exposes /dev/dxg and mounts the Linux GPU libraries that come with
// the Windows drivers at the paths WSL2 uses, where they expect each other.
func addGPU(spec *container.Spec) {
	spec.GPU = true
	const lib = "/usr/lib/wsl/lib"
	sys := filepath.Join(os.Getenv("SystemRoot"), "System32")
	// Two Windows directories make up WSL2's library directory: drivers fill
	// the first, WSL itself provides libdxcore. The path is fixed, Intel's
	// runtime opens libdxcore there by its full name.
	for _, dir := range []string{filepath.Join(sys, `lxss\lib`), filepath.Join(os.Getenv("ProgramFiles"), `WSL\lib`)} {
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if !e.IsDir() {
				spec.Binds = append(spec.Binds, container.Bind{Host: filepath.Join(dir, e.Name()), Guest: lib + "/" + e.Name(), ReadOnly: true})
			}
		}
	}
	spec.Binds = append(spec.Binds, container.Bind{Host: filepath.Join(sys, `DriverStore\FileRepository`), Guest: "/usr/lib/wsl/drivers", ReadOnly: true})
	spec.Env = append([]string{"LD_LIBRARY_PATH=" + lib}, spec.Env...)
}
