// Command package prepares what the installers of bacon contain (see
// packaging/README.md). It runs on the system that the installer is for.
//
//	go run ./tools/package contrib -goarch arm64 -out stage/docker-cli
//	go run ./tools/package wxs -dir stage/docker-cli -ref DOCKERCLIFOLDER -group DockerCli -out docker-cli.wxs
//	go run ./tools/package rtf -in LICENSE -out license.rtf
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/shibukawa/bacon/internal/dockercli"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "contrib":
		err = contrib(os.Args[2:])
	case "virglrenderer":
		err = virglrenderer(os.Args[2:])
	case "macos":
		err = macos(os.Args[2:])
	case "infoplist":
		err = infoPlist(os.Args[2:])
	case "wxs":
		err = wxs(os.Args[2:])
	case "rtf":
		err = rtf(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "package:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  package contrib [-goos OS] [-goarch ARCH] -out DIR
                                              bacon-docker of bacon-contrib, checked, into DIR
  package virglrenderer [-goos OS] [-goarch ARCH] -out DIR
                                              virglrenderer of bacon-contrib, checked, as DIR
  package macos -out DIR                      bacon-stub and libbacon-audio of bacon-contrib, checked, as DIR
  package infoplist -plist FILE PROGRAM       puts an Info.plist into a macOS program (before codesign)
  package wxs -dir DIR -ref ID -group ID -out FILE
                                              a WiX fragment with every file below DIR
  package rtf [-font NAME] -in FILE -out FILE plain text as RTF, for the license pages`)
	os.Exit(2)
}

// contrib puts bacon-docker for this system and the architecture into a
// directory, as "bacon docker install" would: the same release, checked
// against the same SHA-256.
func contrib(args []string) error {
	fl := flag.NewFlagSet("contrib", flag.ExitOnError)
	goos := fl.String("goos", runtime.GOOS, "system of the installer")
	goarch := fl.String("goarch", runtime.GOARCH, "architecture of the installer")
	out := fl.String("out", "", "directory to fill")
	fl.Parse(args)
	if *out == "" {
		usage()
	}
	// The program in the archive is checked for by the name it has on this
	// system, so Windows and the others cannot stand in for each other.
	if (*goos == "windows") != (runtime.GOOS == "windows") {
		return fmt.Errorf("the package for %s is made on %s", *goos, *goos)
	}
	pkg, ok := dockercli.For(*goos, *goarch)
	if !ok {
		return fmt.Errorf("bacon-contrib has no docker command for %s/%s", *goos, *goarch)
	}
	dir, err := filepath.Abs(*out)
	if err != nil {
		return err
	}
	inst := &dockercli.Installer{Dir: dir, Package: &pkg}
	fmt.Printf("%s%s -> %s\n", dockercli.URL, pkg.File, dir)
	return inst.Install(context.Background())
}

// The release of bacon-contrib with virglrenderer, for Vulkan with --gpus, and
// the SHA-256 that its SHA256SUMS says. Linux takes the distribution's.
const virglRelease = "virglrenderer-1.3.0-4"

var virglPackages = map[string]dockercli.Package{
	"windows/arm64": {File: virglRelease + "-windows-arm64.zip", SHA256: "87feac8120c4a577355fcf37b516d3b4bcb2e4ce5e93e50abb1d2e00ef296c7c"},
	"windows/amd64": {File: virglRelease + "-windows-x64.zip", SHA256: "2b3597a4e272b5bc281f8fff0307f0c2e3b6e5ffc46c63d78548a1ddab7d04de"},
	"darwin/arm64":  {File: virglRelease + "-macos-arm64.tar.gz", SHA256: "224325066988cc702fc7b6ee105c5a1aba05e400efaf317d848c40cabf5f6a05"},
}

// virglrenderer puts the package into a new directory: virglrenderer.dll on
// Windows, lib and libexec (with MoltenVK) on macOS, and licenses.
func virglrenderer(args []string) error {
	fl := flag.NewFlagSet("virglrenderer", flag.ExitOnError)
	goos := fl.String("goos", runtime.GOOS, "system of the installer")
	goarch := fl.String("goarch", runtime.GOARCH, "architecture of the installer")
	out := fl.String("out", "", "directory to make")
	fl.Parse(args)
	if *out == "" {
		usage()
	}
	base := "https://github.com/shibukawa/bacon-contrib/releases/download/" + virglRelease + "/"
	pkg, ok := virglPackages[*goos+"/"+*goarch]
	if !ok {
		return fmt.Errorf("bacon-contrib has no virglrenderer for %s/%s", *goos, *goarch)
	}
	fmt.Printf("%s%s -> %s\n", base, pkg.File, *out)
	return dockercli.Fetch(context.Background(), base, pkg, *out)
}

// The release of bacon-contrib with bacon's own C for macOS (macos/ there):
// bin/bacon-stub and lib/libbacon-audio.dylib, built so that bacon needs no C
// compiler. The SHA-256 is what its SHA256SUMS says.
const macosRelease = "macos-1"

var macosPackage = dockercli.Package{File: "bacon-" + macosRelease + "-macos-arm64.tar.gz", SHA256: "4135ab112ef12a651beb6885d3e9a72ee33ad672871cdb2027a4bff1298cd4b9"}

// macos puts the package into a new directory: bin, lib and LICENSE.
func macos(args []string) error {
	fl := flag.NewFlagSet("macos", flag.ExitOnError)
	out := fl.String("out", "", "directory to make")
	fl.Parse(args)
	if *out == "" {
		usage()
	}
	base := "https://github.com/shibukawa/bacon-contrib/releases/download/" + macosRelease + "/"
	fmt.Printf("%s%s -> %s\n", base, macosPackage.File, *out)
	return dockercli.Fetch(context.Background(), base, macosPackage, *out)
}

// wxs writes a fragment that installs every file below dir into the
// directory ref, as the component group.
func wxs(args []string) error {
	fl := flag.NewFlagSet("wxs", flag.ExitOnError)
	dir := fl.String("dir", "", "directory with the files")
	ref := fl.String("ref", "", "Id of the directory they go into")
	group := fl.String("group", "", "Id of the component group")
	out := fl.String("out", "", "file to write")
	fl.Parse(args)
	if *dir == "" || *ref == "" || *group == "" || *out == "" {
		usage()
	}
	root, err := filepath.Abs(*dir)
	if err != nil {
		return err
	}
	var files []string
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			rel, _ := filepath.Rel(root, p)
			files = append(files, filepath.ToSlash(rel))
		} else if !d.IsDir() {
			return fmt.Errorf("%s is not a file; MSI has only files and directories", p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(files)
	if len(files) == 0 {
		return fmt.Errorf("%s has no files", root)
	}
	return os.WriteFile(*out, []byte(fragment(root, *ref, *group, files)), 0o644)
}

// id makes a WiX identifier from a path: the same path always gets the
// same one, so that upgrades replace the files of the version before.
func id(prefix, path string) string {
	h := sha256.Sum256([]byte(path))
	return prefix + hex.EncodeToString(h[:12])
}

// fragment is the WiX source. Paths are below root and use slashes.
func fragment(root, ref, group string, files []string) string {
	// The directories, as a tree under ref.
	type node struct {
		name     string
		children map[string]*node
	}
	top := &node{children: map[string]*node{}}
	for _, f := range files {
		n := top
		parts := strings.Split(f, "/")
		for _, d := range parts[:len(parts)-1] {
			c := n.children[d]
			if c == nil {
				c = &node{name: d, children: map[string]*node{}}
				n.children[d] = c
			}
			n = c
		}
	}
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"utf-8\"?>\n")
	b.WriteString("<!-- Written by tools/package wxs; do not edit. -->\n")
	b.WriteString("<Wix xmlns=\"http://wixtoolset.org/schemas/v4/wxs\">\n  <Fragment>\n")
	fmt.Fprintf(&b, "    <DirectoryRef Id=\"%s\">\n", ref)
	var dirs func(n *node, path, indent string)
	dirs = func(n *node, path, indent string) {
		names := make([]string, 0, len(n.children))
		for k := range n.children {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			p := k
			if path != "" {
				p = path + "/" + k
			}
			fmt.Fprintf(&b, "%s<Directory Id=\"%s\" Name=\"%s\">\n", indent, id("d", p), xmlEscape(k))
			dirs(n.children[k], p, indent+"  ")
			fmt.Fprintf(&b, "%s</Directory>\n", indent)
		}
	}
	dirs(top, "", "      ")
	b.WriteString("    </DirectoryRef>\n")
	fmt.Fprintf(&b, "    <ComponentGroup Id=\"%s\">\n", group)
	for _, f := range files {
		d := ref
		if i := strings.LastIndex(f, "/"); i >= 0 {
			d = id("d", f[:i])
		}
		src := filepath.Join(root, filepath.FromSlash(f))
		fmt.Fprintf(&b, "      <Component Id=\"%s\" Directory=\"%s\"><File Id=\"%s\" Source=\"%s\" KeyPath=\"yes\" /></Component>\n",
			id("c", f), d, id("f", f), xmlEscape(src))
	}
	b.WriteString("    </ComponentGroup>\n  </Fragment>\n</Wix>\n")
	return b.String()
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

// rtf writes plain text as RTF in a fixed-width font, so that a license
// keeps its indentation on the license pages of the installers.
func rtf(args []string) error {
	fl := flag.NewFlagSet("rtf", flag.ExitOnError)
	in := fl.String("in", "", "text file")
	out := fl.String("out", "", "RTF file to write")
	font := fl.String("font", "Consolas", "fixed-width font: Consolas on Windows, Menlo on macOS")
	fl.Parse(args)
	if *in == "" || *out == "" {
		usage()
	}
	text, err := os.ReadFile(*in)
	if err != nil {
		return err
	}
	return os.WriteFile(*out, []byte(toRTF(string(text), *font)), 0o644)
}

func toRTF(text, font string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `{\rtf1\ansi\deff0{\fonttbl{\f0\fmodern %s;}}\f0\fs16 `, font)
	for _, r := range strings.ReplaceAll(text, "\r\n", "\n") {
		switch {
		case r == '\\' || r == '{' || r == '}':
			b.WriteRune('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString("\\par\n")
		case r == '\t':
			b.WriteString("\\tab ")
		case r > 0x7f:
			// \uN takes a signed 16-bit number; others need surrogates,
			// which a license does not have.
			fmt.Fprintf(&b, "\\u%d?", int16(r))
		default:
			b.WriteRune(r)
		}
	}
	b.WriteString("}\n")
	return b.String()
}
