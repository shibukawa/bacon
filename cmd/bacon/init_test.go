package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitProject(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"scripts": {"start": "node app.js"}}`), 0o644)
	// Node by its number, yarn, no build, the rest by default; the input
	// ends before the last question.
	if code := initProject(dir, strings.NewReader("3\n\nyarn\n\n\n"), io.Discard); code != 0 {
		t.Fatalf("exit %d", code)
	}
	df, _ := os.ReadFile(filepath.Join(dir, "Dockerfile"))
	for _, w := range []string{"RUN corepack enable", "yarn install --production", `CMD ["yarn","start"]`, "EXPOSE 3000"} {
		if !strings.Contains(string(df), w) {
			t.Errorf("Dockerfile has no %q:\n%s", w, df)
		}
	}

	// The files are there now: without a yes they stay as they are.
	os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("mine"), 0o644)
	if code := initProject(dir, strings.NewReader("\n"), io.Discard); code == 0 {
		t.Error("replaced the files without a yes")
	}
	if df, _ := os.ReadFile(filepath.Join(dir, "Dockerfile")); string(df) != "mine" {
		t.Errorf("Dockerfile: %q", df)
	}
	if code := initProject(dir, strings.NewReader("y\n"), io.Discard); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if df, _ := os.ReadFile(filepath.Join(dir, "Dockerfile")); string(df) == "mine" {
		t.Error("Dockerfile was not replaced")
	}
}
