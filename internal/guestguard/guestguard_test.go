package guestguard

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/apisock"
)

// clientPID is the header in which a client of the test names its process.
const clientPID = "Client-Pid"

// TestMain doubles as the client process: "plain" stands for the docker CLI
// and "marked" for a bacon process running containers.
func TestMain(m *testing.M) {
	mode := os.Getenv("GUESTGUARD_CLIENT")
	if mode == "" {
		os.Exit(m.Run())
	}
	if mode != "plain" {
		if err := MarkProcess(); err != nil {
			os.Stdout.WriteString("mark: " + err.Error())
			os.Exit(0)
		}
	}
	addr := os.Getenv("GUESTGUARD_ADDR")
	if mode == "marked-close" {
		// Fire a request and exit at once, so the owner may be gone.
		c, err := net.Dial("tcp", addr)
		if err == nil {
			io.WriteString(c, "POST / HTTP/1.1\r\nHost: x\r\n"+clientPID+": "+strconv.Itoa(os.Getpid())+"\r\nContent-Length: 0\r\n\r\n")
			if os.Getpid()%2 == 0 {
				c.Close()
			}
		}
		os.Stdout.WriteString("sent")
		os.Exit(0)
	}
	cl := http.Client{Timeout: 10 * time.Second}
	url := "http://" + addr + "/"
	if strings.Contains(addr, "://") { // a socket or pipe
		cl.Transport, url = apisock.Transport(addr), "http://docker/"
	}
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set(clientPID, strconv.Itoa(os.Getpid()))
	r, err := cl.Do(req)
	if err != nil {
		os.Stdout.WriteString("refused")
		os.Exit(0)
	}
	io.Copy(os.Stdout, r.Body)
	os.Exit(0)
}

func runClient(t *testing.T, mode, addr string) string {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "GUESTGUARD_CLIENT="+mode, "GUESTGUARD_ADDR="+addr)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// served tells what the listener let through, for a failure that is rare: who
// sent the request, and which process the connection is found to belong to
// while it is still open.
func served(r *http.Request) string {
	s := fmt.Sprintf("%s from %s by process %s", r.Method, r.RemoteAddr, r.Header.Get(clientPID))
	local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	remote, err := net.ResolveTCPAddr("tcp", r.RemoteAddr)
	la, ok := addrPort(local)
	ra, ok2 := addrPort(remote)
	if err != nil || !ok || !ok2 {
		return s
	}
	pid, err := ownerPID(ra, la)
	s += fmt.Sprintf("; the connection belongs to process %d (%v)", pid, err)
	if p, err := openProcess(pid); err == nil {
		s += fmt.Sprintf(", runs containers: %v, ended: %v", p.runsContainers(), p.ended())
		p.close()
	}
	return s
}

func hostIPv4(t *testing.T) string {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsGlobalUnicast() {
			return n.IP.String()
		}
	}
	return ""
}

func TestListener(t *testing.T) {
	cases := []struct{ name, listen, dial string }{
		{"loopback4", "127.0.0.1:0", "127.0.0.1"},
		{"loopback6", "[::1]:0", "::1"},
		{"dualstack", "[::]:0", "127.0.0.1"},
		{"interface", "", hostIPv4(t)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.dial == "" {
				t.Skip("no interface address")
			}
			if c.listen == "" {
				c.listen = c.dial + ":0"
			}
			ln, err := net.Listen("tcp", c.listen)
			if err != nil {
				t.Skip(err)
			}
			defer ln.Close()
			var log bytes.Buffer
			hits := make(chan string, 100)
			var mu sync.Mutex
			var let []string
			go http.Serve(Listener(ln, &log), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				d := served(r)
				mu.Lock()
				let = append(let, d)
				mu.Unlock()
				hits <- r.Method
				io.WriteString(w, "ok")
			}))
			_, port, _ := net.SplitHostPort(ln.Addr().String())
			addr := net.JoinHostPort(c.dial, port)

			if got := runClient(t, "marked", addr); got != "refused" {
				t.Errorf("container process: got %q, want refused", got)
			}
			for range 25 {
				if got := runClient(t, "marked-close", addr); got != "sent" {
					t.Errorf("container process: got %q", got)
				}
			}
			// The listener still works, and accepts in order, so anything the
			// marked clients got through has been counted by now.
			if got := runClient(t, "plain", addr); got != "ok" {
				t.Errorf("ordinary process: got %q, want ok", got)
			}
			time.Sleep(100 * time.Millisecond)
			if n := len(hits); n != 1 {
				t.Errorf("handler ran %d times, want 1", n)
			}
			if !strings.Contains(log.String(), "runs containers") {
				t.Errorf("rejection not logged: %q", log.String())
			}
			if t.Failed() {
				mu.Lock()
				t.Logf("this process is %d, listening on %s; let through:\n%s\nrefused:\n%s", os.Getpid(), ln.Addr(), strings.Join(let, "\n"), log.String())
				mu.Unlock()
			}
		})
	}
}

// TestSocketListener checks the socket (named pipe on Windows) that bacon
// serve listens on by default: its peer is known from the connection itself.
func TestSocketListener(t *testing.T) {
	host := apisock.Default(t.TempDir())
	ln, err := apisock.Listen(host)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var log bytes.Buffer
	go http.Serve(Listener(ln, &log), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	if got := runClient(t, "marked", host); got != "refused" {
		t.Errorf("container process: got %q, want refused", got)
	}
	if got := runClient(t, "plain", host); got != "ok" {
		t.Errorf("ordinary process: got %q, want ok (%s)", got, log.String())
	}
	if !strings.Contains(log.String(), "runs containers") {
		t.Errorf("rejection not logged: %q", log.String())
	}
}
