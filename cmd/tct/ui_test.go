package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/shibukawa/tct/internal/api"
	"github.com/shibukawa/tct/internal/guestguard"
	"github.com/shibukawa/tct/internal/image"
)

func TestServeUI(t *testing.T) {
	if !guestguard.Supported {
		t.Skip("the API refuses every connection on this OS so far")
	}
	root := t.TempDir()
	if _, err := uiURL(root); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Errorf("without ui.json: %v", err)
	}
	store, err := image.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	d, err := api.NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, addr := range []string{"0.0.0.0:0", ":0", "192.168.1.2:0", "example.com:0", "127.0.0.1"} {
		if err := serveUI(d, addr); err == nil {
			t.Errorf("%s was accepted", addr)
		}
	}
	for range 2 { // the second one replaces the file
		if err := serveUI(d, "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
		url, err := uiURL(root)
		if err != nil || !strings.HasPrefix(url, "http://127.0.0.1:") || !strings.Contains(url, "/#token=") {
			t.Errorf("url %q, %v", url, err)
		}
	}
	checkPrivate(t, uiFile(root))

	// Another server has the port now.
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	b := `{"Addr":"` + strings.TrimPrefix(other.URL, "http://") + `","Token":"x"}`
	if err := os.WriteFile(uiFile(root), []byte(b), 0o600); err != nil {
		t.Fatal(err)
	}
	if u, err := uiURL(root); err == nil {
		t.Errorf("opens another server: %s", u)
	}
}
