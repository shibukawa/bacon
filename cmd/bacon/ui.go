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

	"github.com/shibukawa/bacon/internal/hostos"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/guestguard"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/monitor"
)

const defaultUI = "127.0.0.1:2370"

// uiInfo is ui.json in BACON_HOME: how `bacon ui` reaches the monitor of the last
// `bacon serve`.
type uiInfo struct {
	Addr  string
	Token string // of this run

	// The page for looking from other machines, if bacon serve -ui-remote.
	ViewAddr  string `json:",omitempty"`
	ViewToken string `json:",omitempty"`
}

func uiFile(root string) string { return filepath.Join(root, "ui.json") }

// serveUI starts the monitor on addr, and if remote is not "" the page for
// looking from other machines on remote. engine is the address of the Engine
// API, which the settings page shows, and features are what it can turn on
// and off.
func serveUI(d *api.Daemon, engine, addr, remote string, features []monitor.Feature) error {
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
	var view net.Listener
	if remote != "" {
		if _, _, err := net.SplitHostPort(remote); err != nil {
			ln.Close()
			return fmt.Errorf("-ui-remote %s: %w", remote, err)
		}
		if view, err = net.Listen("tcp", remote); err != nil {
			ln.Close()
			return err
		}
	}
	s := monitor.New(d)
	info := uiInfo{Addr: ln.Addr().String(), Token: s.Token}
	s.About, s.Features = monitor.About{Home: d.Store.Root, Engine: engine, Monitor: info.Addr}, features
	if view != nil {
		info.ViewAddr, info.ViewToken = view.Addr().String(), s.ViewToken
		s.About.Remote = info.ViewAddr
	}
	b, _ := json.Marshal(info)
	if err := hostos.WritePrivate(uiFile(d.Store.Root), b); err != nil {
		ln.Close()
		if view != nil {
			view.Close()
		}
		return err
	}
	fmt.Fprintf(os.Stderr, "bacon: monitor on http://%s; open it with: bacon ui\n", ln.Addr())
	if view != nil {
		fmt.Fprintf(os.Stderr, "bacon: monitor for looking from other machines on http://%s; get its address with: bacon ui -remote\n", view.Addr())
	}
	if err := s.KeepFiles(os.TempDir()); err != nil {
		fmt.Fprintln(os.Stderr, "bacon: the monitor cannot keep files:", err)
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
	if view != nil {
		vs := &http.Server{Handler: s.Viewer(), ReadHeaderTimeout: 10 * time.Second}
		go vs.Serve(guestguard.Listener(view, os.Stderr))
	}
	return nil
}

// cmdUI opens the monitor of the running `bacon serve` in the browser.
func cmdUI(args []string) int {
	fs := flag.NewFlagSet("ui", flag.ExitOnError)
	print := fs.Bool("print", false, "print the address instead of opening it; it contains the token")
	remote := fs.Bool("remote", false, "print the addresses of the page for other machines (bacon serve -ui-remote)")
	fs.Parse(args)
	if fs.NArg() != 0 {
		usage()
	}
	if *remote {
		urls, err := remoteURLs(image.DefaultRoot())
		if err != nil {
			fmt.Fprintln(os.Stderr, "bacon: ui:", err)
			return 1
		}
		for _, u := range urls {
			fmt.Println(u)
		}
		return 0
	}
	url, err := uiURL(image.DefaultRoot())
	if err != nil {
		fmt.Fprintln(os.Stderr, "bacon: ui:", err)
		return 1
	}
	if *print {
		fmt.Println(url)
		return 0
	}
	if err := hostos.OpenURL(url); err != nil {
		fmt.Fprintln(os.Stderr, "bacon: ui: cannot open the browser:", err)
		return 1
	}
	return 0
}

// uiURL returns the address of the running monitor with its token. The part
// after # is not sent to servers.
func uiURL(root string) (string, error) {
	i, err := runningUI(root)
	if err != nil {
		return "", err
	}
	return "http://" + i.Addr + "/#token=" + i.Token, nil
}

var notRunning = errors.New("the monitor is not running; start it with: bacon serve")

// runningUI reads ui.json, and checks that its monitor still runs: the file
// outlives bacon serve.
func runningUI(root string) (uiInfo, error) {
	var i uiInfo
	b, err := os.ReadFile(uiFile(root))
	if errors.Is(err, os.ErrNotExist) {
		return i, notRunning
	}
	if err != nil {
		return i, err
	}
	if err := json.Unmarshal(b, &i); err != nil {
		return i, fmt.Errorf("%s: %w", uiFile(root), err)
	}
	req, err := http.NewRequest("GET", "http://"+i.Addr+"/api/", nil)
	if err != nil {
		return i, err
	}
	req.Header.Set("Authorization", "Bearer "+i.Token)
	c := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}} // no proxy
	res, err := c.Do(req)
	if err != nil {
		return i, notRunning
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		return i, notRunning
	}
	return i, nil
}

// remoteURLs returns the addresses of the page for other machines, with its
// token. For a listener on all addresses, there is one for each address of
// this machine that others may reach.
func remoteURLs(root string) ([]string, error) {
	i, err := runningUI(root)
	if err != nil {
		return nil, err
	}
	if i.ViewAddr == "" {
		return nil, errors.New("there is no page for other machines; start bacon serve with -ui-remote HOST:PORT")
	}
	host, port, err := net.SplitHostPort(i.ViewAddr)
	if err != nil {
		return nil, err
	}
	hosts := []string{host}
	if ip, err := netip.ParseAddr(host); err == nil && ip.IsUnspecified() {
		hosts = nil
		addrs, _ := net.InterfaceAddrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip, ok := netip.AddrFromSlice(n.IP)
			ip = ip.Unmap()
			if !ok || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.Is6() && host == "0.0.0.0" {
				continue // 0.0.0.0 is only IPv4
			}
			hosts = append(hosts, ip.String())
		}
	}
	var urls []string
	for _, h := range hosts {
		urls = append(urls, "http://"+net.JoinHostPort(h, port)+"/#token="+i.ViewToken)
	}
	return urls, nil
}
