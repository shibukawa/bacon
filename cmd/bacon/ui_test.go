package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/guestguard"
	"github.com/shibukawa/bacon/internal/image"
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
		if _, err := serveUI(d, "", addr, "", nil, nil, newActivity()); err == nil {
			t.Errorf("%s was accepted", addr)
		}
	}
	for range 2 { // the second one replaces the file
		if _, err := serveUI(d, "", "127.0.0.1:0", "", nil, nil, newActivity()); err != nil {
			t.Fatal(err)
		}
		url, err := uiURL(root)
		if err != nil || !strings.HasPrefix(url, "http://127.0.0.1:") || !strings.Contains(url, "/#token=") {
			t.Errorf("url %q, %v", url, err)
		}
	}
	if _, err := remoteURLs(root); err == nil || !strings.Contains(err.Error(), "-ui-remote") {
		t.Errorf("without -ui-remote: %v", err)
	}
	if _, err := serveUI(d, "", "127.0.0.1:0", "nonsense", nil, nil, newActivity()); err == nil {
		t.Error("-ui-remote nonsense was accepted")
	}
	if _, err := serveUI(d, "", "127.0.0.1:0", "127.0.0.1:0", nil, nil, newActivity()); err != nil {
		t.Fatal(err)
	}
	urls, err := remoteURLs(root)
	if err != nil || len(urls) != 1 || !strings.HasPrefix(urls[0], "http://127.0.0.1:") || !strings.Contains(urls[0], "/#token=") {
		t.Fatalf("remote %q, %v", urls, err)
	}
	local, _ := uiURL(root)
	if strings.Split(local, "#")[1] == strings.Split(urls[0], "#")[1] {
		t.Error("the same token for both pages")
	}
	page, token, _ := strings.Cut(urls[0], "/#token=")
	req, _ := http.NewRequest("GET", page+"/api/containers/x/env?name=A", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 403 {
		t.Errorf("env on the remote page: %v %v", res, err)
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
