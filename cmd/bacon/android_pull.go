package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/androidimg"
	"github.com/shibukawa/bacon/internal/home"
	"github.com/shibukawa/bacon/internal/image"
	"golang.org/x/term"
)

// androidPull is bacon android pull: it downloads the SDK's system image
// from Google and a Cuttlefish build from AOSP's CI, and makes bacon's
// Android image of them on this machine (androidimg). Google's image comes
// with the Android SDK's license, so bacon does not serve converted copies:
// each user agrees to it and pulls from Google.
func androidPull(args []string) int {
	fs := newFlags("android pull")
	accept := fs.Bool("accept-license", false, "agree to the license of the SDK's system image without reading it (else it is shown and asked about)")
	arch := runtime.GOARCH
	for i, a := range args { // before the flags: --name's default is the release's
		if v, ok := strings.CutPrefix(a, "--arch="); ok {
			arch = v
		} else if a == "--arch" && i+1 < len(args) {
			arch = args[i+1]
		}
	}
	version := androidimg.Versions[0]
	for _, a := range args { // the release: Android's version, the one argument
		if n, err := strconv.Atoi(a); err == nil {
			version = n
		}
	}
	play := slices.Contains(args, "--play")
	of := androidimg.ReleaseOf
	if play {
		of = androidimg.PlayReleaseOf
	}
	rel, relErr := of(version, arch)
	defaultName := rel.Name()
	name := fs.String("name", defaultName, "the image to make (the default is also android:VERSION, for this computer's processor)")
	fs.String("arch", runtime.GOARCH, "the processor of the image: arm64 or amd64 (x86_64)")
	fs.Bool("play", false, "the image with Google Play (android:17-play), not Google APIs")
	keep := fs.Bool("keep", false, "keep the unpacked images (several GB) for the next pull")
	verbose := fs.BoolP("verbose", "v", false, "tell each APEX and patch")
	parseFlags(fs, "android pull", args, "[OPTIONS] [17|16|14]")
	if _, err := strconv.Atoi(fs.Arg(0)); fs.NArg() > 1 || fs.NArg() == 1 && err != nil {
		fmt.Fprintf(os.Stderr, "%s android pull takes at most 1 argument: Android's version, 17 (the default), 16 or 14\n", prog())
		return 1
	}
	store := openStore()
	dir := filepath.Join(home.Cache(store.Root), "android")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if relErr != nil {
		return fail(relErr)
	}
	if err := acceptLicense(ctx, dir, rel.SDK, *accept); err != nil {
		if errors.Is(err, errLicense) {
			fmt.Fprintf(os.Stderr, "%s: %v\n", prog(), err)
			return 1
		}
		return fail(err)
	}
	p := newProgress()
	fetch := func(d *androidimg.Download) (string, error) {
		if d == nil {
			return "", nil
		}
		f, err := androidimg.Fetch(ctx, filepath.Join(dir, "dl"), *d, p.bytes("downloading"))
		p.done()
		return f, err
	}
	var files []string
	// $BACON_ANDROID_CODEC2, _CAMERA and _VULKAN: a package of bacon-contrib
	// that was built here, in place of the release's (to try it).
	local := []string{"", "", "", "BACON_ANDROID_CODEC2", "BACON_ANDROID_CAMERA", "BACON_ANDROID_VULKAN", ""}
	for i, d := range []*androidimg.Download{&rel.SDK, rel.Cuttlefish, rel.Venus, rel.Codec2, rel.Camera, rel.Vulkan, rel.IME} {
		if f := os.Getenv(local[i]); local[i] != "" && f != "" {
			fmt.Fprintf(os.Stderr, "%s: %s\n", local[i], f)
			files = append(files, f)
			continue
		}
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
	if files[6] != "" {
		if src.IME, err = androidimg.VendorFiles(files[6]); err != nil {
			return fail(err)
		}
	}
	if files[4] != "" {
		if src.Camera, err = androidimg.VendorFiles(files[4]); err != nil {
			return fail(err)
		}
	}
	if files[5] != "" {
		if src.Vulkan, err = androidimg.VendorFiles(files[5]); err != nil {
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
	if *name == defaultName && arch == runtime.GOARCH {
		// The one to run: bacon run android:17.
		im.Names = append(im.Names, image.NormalizeName(rel.Short()))
		if err := store.SetNames(im); err != nil {
			return fail(err)
		}
	}
	fmt.Printf("%s %s\n", *name, strings.TrimPrefix(im.ID, "sha256:")[:12])
	cleanAndroid(filepath.Join(dir, "dl"))
	return 0
}

// cleanAndroid removes what earlier pulls left: the Android images that
// lost their name to a newer pull (and that no container uses; bacon
// serve's prune decides), and the downloads that no release needs.
func cleanAndroid(dl string) {
	var pruned struct {
		ImagesDeleted  []map[string]string
		SpaceReclaimed int64
	}
	filters := url.QueryEscape(`{"label":["` + androidimg.Label + `"]}`)
	if err := mustEngine().do("POST", "/images/prune?filters="+filters, nil, &pruned); err != nil {
		fmt.Fprintf(os.Stderr, "%s: the old Android images stay: %v\n", prog(), err)
	} else if n := countDeleted(pruned.ImagesDeleted); n > 0 {
		fmt.Fprintf(os.Stderr, "removed %d old Android image(s), %s\n", n, humanSize(pruned.SpaceReclaimed))
	}
	var freed int64
	for _, f := range androidimg.StaleDownloads(dl) {
		if st, err := os.Stat(f); err == nil && os.Remove(f) == nil {
			freed += st.Size()
		}
	}
	if freed > 0 {
		fmt.Fprintf(os.Stderr, "removed old downloads, %s\n", humanSize(freed))
	}
}

func countDeleted(d []map[string]string) int {
	n := 0
	for _, m := range d {
		if _, ok := m["Deleted"]; ok {
			n++
		}
	}
	return n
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
