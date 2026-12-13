package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/shibukawa/tct/internal/hostos"

	"github.com/shibukawa/tct/internal/api"
	"github.com/shibukawa/tct/internal/guestguard"
	"github.com/shibukawa/tct/internal/image"
	"github.com/shibukawa/tct/internal/monitor"
)

const defaultUI = "127.0.0.1:2370"

// uiInfo is ui.json in TCT_HOME: how `tct ui` reaches the monitor of the last
// `tct serve`.
type uiInfo struct {
	Addr  string
	Token string // of this run
}

func uiFile(root string) string { return filepath.Join(root, "ui.json") }

// serveUI starts the monitor on addr.
func serveUI(d *api.Daemon, addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if ip, err := netip.ParseAddr(host); host != "localhost" && (err != nil || !ip.IsLoopback()) {
		return fmt.Errorf("-ui %s: only addresses of this machine like %s are allowed", addr, defaultUI)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	s := monitor.New(d)
	b, _ := json.Marshal(uiInfo{ln.Addr().String(), s.Token})
	if err := hostos.WritePrivate(uiFile(d.Store.Root), b); err != nil {
		ln.Close()
		return err
	}
	fmt.Fprintf(os.Stderr, "tct: monitor on http://%s; open it with: tct ui\n", ln.Addr())
	if err := s.KeepFiles(os.TempDir()); err != nil {
		fmt.Fprintln(os.Stderr, "tct: the monitor cannot keep files:", err)
	}
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	go s.Run(context.Background())
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-stop
		s.Close()
		os.Exit(130)
	}()
	go srv.Serve(guestguard.Listener(ln, os.Stderr))
	return nil
}

// cmdUI opens the monitor of the running `tct serve` in the browser.
func cmdUI(args []string) int {
	fs := flag.NewFlagSet("ui", flag.ExitOnError)
	print := fs.Bool("print", false, "print the address instead of opening it; it contains the token")
	fs.Parse(args)
	if fs.NArg() != 0 {
		usage()
	}
	url, err := uiURL(image.DefaultRoot())
	if err != nil {
		fmt.Fprintln(os.Stderr, "tct: ui:", err)
		return 1
	}
	if *print {
		fmt.Println(url)
		return 0
	}
	if err := hostos.OpenURL(url); err != nil {
		fmt.Fprintln(os.Stderr, "tct: ui: cannot open the browser:", err)
		return 1
	}
	return 0
}

// uiURL returns the address of the running monitor with its token. The part
// after # is not sent to servers.
func uiURL(root string) (string, error) {
	notRunning := errors.New("the monitor is not running; start it with: tct serve")
	b, err := os.ReadFile(uiFile(root))
	if errors.Is(err, os.ErrNotExist) {
		return "", notRunning
	}
	if err != nil {
		return "", err
	}
	var i uiInfo
	if err := json.Unmarshal(b, &i); err != nil {
		return "", fmt.Errorf("%s: %w", uiFile(root), err)
	}
	// The file outlives tct serve.
	req, err := http.NewRequest("GET", "http://"+i.Addr+"/api/", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+i.Token)
	c := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}} // no proxy
	res, err := c.Do(req)
	if err != nil {
		return "", notRunning
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		return "", notRunning
	}
	return "http://" + i.Addr + "/#token=" + i.Token, nil
}
