package main

import (
	"encoding/xml"
	"path/filepath"
	"strings"
	"testing"
)

func TestFragment(t *testing.T) {
	files := []string{"bacon-docker.exe", "cli-plugins/docker-compose.exe", "licenses/a&b/LICENSE", "licenses/a&b/NOTICE"}
	src := fragment(`C:\stage\docker-cli`, "DOCKERCLIFOLDER", "DockerCli", files)
	var doc struct {
		Fragment struct {
			Dirs struct {
				ID   string `xml:"Id,attr"`
				Dirs []struct {
					Name string `xml:"Name,attr"`
				} `xml:"Directory"`
			} `xml:"DirectoryRef"`
			Group struct {
				Components []struct {
					Directory string `xml:"Directory,attr"`
					File      struct {
						ID     string `xml:"Id,attr"`
						Source string `xml:"Source,attr"`
					} `xml:"File"`
				} `xml:"Component"`
			} `xml:"ComponentGroup"`
		} `xml:"Fragment"`
	}
	if err := xml.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatal(err, src)
	}
	f := doc.Fragment
	if f.Dirs.ID != "DOCKERCLIFOLDER" || len(f.Dirs.Dirs) != 2 || f.Dirs.Dirs[0].Name != "cli-plugins" {
		t.Errorf("directories: %+v", f.Dirs)
	}
	if len(f.Group.Components) != len(files) {
		t.Fatalf("%d components for %d files", len(f.Group.Components), len(files))
	}
	ids := map[string]bool{}
	for i, c := range f.Group.Components {
		if ids[c.File.ID] || len(c.File.ID) > 72 {
			t.Errorf("file id %q is not unique or too long", c.File.ID)
		}
		ids[c.File.ID] = true
		if !strings.HasSuffix(c.File.Source, strings.ReplaceAll(files[i], "/", string(filepath.Separator))) {
			t.Errorf("source %q for %s", c.File.Source, files[i])
		}
	}
	if f.Group.Components[0].Directory != "DOCKERCLIFOLDER" || f.Group.Components[2].Directory != f.Group.Components[3].Directory {
		t.Error("files are in the wrong directories")
	}
	// The same files give the same source, so that upgrades find them.
	if again := fragment(`C:\stage\docker-cli`, "DOCKERCLIFOLDER", "DockerCli", files); again != src {
		t.Error("not deterministic")
	}
}

func TestRTF(t *testing.T) {
	got := toRTF("a {b} \\c\r\n\td é", "Consolas")
	want := `{\rtf1\ansi\deff0{\fonttbl{\f0\fmodern Consolas;}}\f0\fs16 a \{b\} \\c\par` + "\n" + `\tab d \u233?}` + "\n"
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}
