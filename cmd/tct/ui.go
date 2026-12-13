//go:build windows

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
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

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
	if err := writePrivate(uiFile(d.Store.Root), b); err != nil {
		ln.Close()
		return err
	}
	fmt.Fprintf(os.Stderr, "tct: monitor on http://%s; open it with: tct ui\n", ln.Addr())
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	go s.Run(context.Background())
	go srv.Serve(guestguard.Listener(ln, os.Stderr))
	return nil
}

// writePrivate replaces a file with one that only the user and the system can
// read, also where the folder is open to others.
func writePrivate(name string, b []byte) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;SY)(A;;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d", name, os.Getpid())
	p, err := windows.UTF16PtrFromString(tmp)
	if err != nil {
		return err
	}
	os.Remove(tmp) // the access rights are only set on new files
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	h, err := windows.CreateFile(p, windows.GENERIC_WRITE, 0, sa, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return &os.PathError{Op: "create", Path: tmp, Err: err}
	}
	f := os.NewFile(uintptr(h), tmp)
	_, err = f.Write(b)
	if err = errors.Join(err, f.Close()); err == nil {
		err = os.Rename(tmp, name)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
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
	p, err := windows.UTF16PtrFromString(url)
	if err == nil {
		err = windows.ShellExecute(0, nil, p, nil, nil, windows.SW_SHOWNORMAL)
	}
	if err != nil {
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
