package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/androidimg"
	"github.com/shibukawa/bacon/internal/home"
	"golang.org/x/term"
)

// androidPull is bacon android pull: it downloads the SDK's system image
// from Google and a Cuttlefish build from AOSP's CI, and makes bacon's
// Android image of them on this machine (androidimg). Google's image comes
// with the Android SDK's license, so bacon does not serve converted copies:
// each user agrees to it and pulls from Google.
func androidPull(args []string) int {
	fs := newFlags("android pull")
	accept := fs.Bool("accept-license", false, "agree to the Android SDK's license (https://developer.android.com/studio/terms)")
	arch := runtime.GOARCH
	for i, a := range args { // before the flags: --name's default is the release's
		if v, ok := strings.CutPrefix(a, "--arch="); ok {
			arch = v
		} else if a == "--arch" && i+1 < len(args) {
			arch = args[i+1]
		}
	}
	rel, relErr := androidimg.Android14(arch)
	name := fs.String("name", "android:34-hybrid-"+rel.Tag(), "the image to make")
	fs.String("arch", runtime.GOARCH, "the processor of the image: arm64 or amd64 (x86_64)")
	keep := fs.Bool("keep", false, "keep the unpacked images (several GB) for the next pull")
	verbose := fs.BoolP("verbose", "v", false, "tell each APEX and patch")
	parseFlags(fs, "android pull", args, "[OPTIONS] [34]")
	if fs.NArg() > 1 || fs.NArg() == 1 && fs.Arg(0) != "34" {
		fmt.Fprintf(os.Stderr, "%s android pull: only Android 14 (34) for now\n", prog())
		return 1
	}
	store := openStore()
	dir := filepath.Join(home.Cache(store.Root), "android")
	mark := filepath.Join(dir, "sdk-license-accepted")
	if _, err := os.Stat(mark); err != nil {
		if !*accept {
			fmt.Fprintf(os.Stderr, "%s: the SDK's system image comes with the Android SDK's license:\n"+
				"  https://developer.android.com/studio/terms\n"+
				"Pull with --accept-license once you agree to it.\n", prog())
			return 1
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fail(err)
		}
		os.WriteFile(mark, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	p := newProgress()
	if relErr != nil {
		return fail(relErr)
	}
	fetch := func(d *androidimg.Download) (string, error) {
		if d == nil {
			return "", nil
		}
		f, err := androidimg.Fetch(ctx, filepath.Join(dir, "dl"), *d, p.bytes("downloading"))
		p.done()
		return f, err
	}
	var files []string
	for _, d := range []*androidimg.Download{&rel.SDK, &rel.Cuttlefish, rel.Venus, rel.Codec2, rel.Camera} {
		f, err := fetch(d)
		if err != nil {
			return fail(err)
		}
		files = append(files, f)
	}
	work := filepath.Join(dir, "work")
	if !*keep {
		defer os.RemoveAll(work)
	}
	src, opened, err := androidimg.OpenSources(files[0], files[1], work, p.bytes("unpacking"))
	p.done()
	if err != nil {
		return fail(err)
	}
	defer opened.Close()
	src.ABI = rel.ABI
	if files[2] != "" {
		if src.Venus, err = androidimg.VenusLibrary(files[2]); err != nil {
			return fail(err)
		}
	}
	if files[3] != "" {
		if src.Codec2, err = androidimg.VendorFiles(files[3]); err != nil {
			return fail(err)
		}
	}
	if files[4] != "" {
		if src.Camera, err = androidimg.VendorFiles(files[4]); err != nil {
			return fail(err)
		}
	}
	if *verbose {
		src.Log = func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) }
	}
	write := p.bytes("writing")
	im, err := androidimg.Build(src, store, *name, func(done, total int64) { write(*name, done, total) })
	p.done()
	if err != nil {
		return fail(err)
	}
	fmt.Printf("%s %s\n", *name, strings.TrimPrefix(im.ID, "sha256:")[:12])
	return 0
}

// progress shows how far a step is, on one line of a terminal.
type progress struct {
	tty  bool
	last time.Time
	line bool
}

func newProgress() *progress { return &progress{tty: term.IsTerminal(int(os.Stderr.Fd()))} }

func (p *progress) bytes(verb string) func(name string, done, total int64) {
	return func(name string, done, total int64) {
		if !p.tty || time.Since(p.last) < 200*time.Millisecond {
			return
		}
		p.last = time.Now()
		if total > 0 {
			fmt.Fprintf(os.Stderr, "\r%s %s: %d of %d MB (%d%%)\033[K", verb, name, done>>20, total>>20, done*100/total)
		} else {
			fmt.Fprintf(os.Stderr, "\r%s %s: %d MB\033[K", verb, name, done>>20)
		}
		p.line = true
	}
}

func (p *progress) done() {
	if p.line {
		fmt.Fprint(os.Stderr, "\r\033[K")
		p.line = false
	}
}
