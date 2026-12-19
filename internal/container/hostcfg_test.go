package container

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/whptest"
)

func alpine(t *testing.T) (*image.Store, *image.Image) {
	t.Helper()
	whptest.Need(t)
	store, err := image.Open(image.DefaultRoot())
	if err != nil {
		whptest.Skip(t, err)
	}
	im, err := store.Lookup("alpine")
	if err != nil {
		whptest.Skip(t, "needs the alpine image:", err)
	}
	return store, im
}

func start(t *testing.T, store *image.Store, spec Spec) *Container {
	t.Helper()
	c, err := Create(store, testID(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Remove)
	if err := c.Start(); err != nil {
		c.Close()
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

// TestRunOptions checks the options of docker run that the kernel and the
// container carry out: a volume gets the files of the image, a read-only
// root with writable mounts, sizes of tmpfs and /dev/shm, ulimits, a limit
// of processes, sysctls, DNS settings, --init, --network none, --group-add
// and exec --privileged.
func TestRunOptions(t *testing.T) {
	store, im := alpine(t)
	vol, used, bin, cover, below := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(used, "mine"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var out syncBuf
	c := start(t, store, Spec{
		Image: im, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out, Cmd: []string{"sleep", "60"},
		Binds: []Bind{
			{Host: vol, Guest: "/etc/ssl", CopyUp: true},
			{Host: used, Guest: "/etc/apk", CopyUp: true}, // not empty: left as it is
			{Host: bin, Guest: "/usr/bin", CopyUp: true},
			// A bind mount does not hide the files of the image from a volume below.
			{Host: below, Guest: "/lib/apk/db", CopyUp: true},
			{Host: cover, Guest: "/lib/apk"},
		},
		ReadOnly: true, Tmpfs: []Tmpfs{{Path: "/tmp", Size: 1 << 20}}, ShmSize: 2 << 20,
		Rlimits:   map[int][2]uint64{7: {1000, 2000}},
		PidsLimit: 12,
		Sysctls:   map[string]string{"net.core.somaxconn": "1024", "kernel.shmmax": "1234"},
		DNS:       []string{"9.9.9.9"}, DNSSearch: []string{"example.com"}, DNSOptions: []string{"ndots:2"},
		Init: true, NoNetwork: true, Groups: []string{"wheel", "123"},
	})

	// Copy-up, with links and modes.
	if fi, err := os.Lstat(filepath.Join(bin, "wget")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("/usr/bin/wget in the volume: %v %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(below, "installed")); err != nil {
		t.Errorf("a volume below a bind mount: %v", err)
	}
	if _, err := os.Stat(filepath.Join(vol, "openssl.cnf")); err != nil {
		t.Errorf("openssl.cnf in the volume: %v", err)
	}
	// Host directories show 0777 here without the mode of the image.
	if got := run(t, c, "stat", "-c", "%a %U", "/etc/ssl/private"); got != "750 root" {
		t.Errorf("mode of a directory in the volume: %s", got)
	}
	if got := run(t, c, "ls", "/etc/apk"); got != "mine" {
		t.Errorf("a volume with files got more: %q", got)
	}

	for _, tc := range []struct{ name, script, want string }{
		{"read-only root", `touch /x 2>&1; echo $?`, "touch: /x: Read-only file system\n1"},
		{"volume writable", `touch /etc/ssl/x && echo ok`, "ok"},
		{"tmpfs writable", `touch /tmp/x && echo ok`, "ok"},
		{"tmpfs size", `dd if=/dev/zero of=/tmp/big bs=1024 count=2048 2>&1 | grep -o 'No space left on device' | head -1`, "No space left on device"},
		{"tmpfs df", `df -k /tmp | awk 'NR==2 {print $2}'`, "1024"},
		{"shm df", `df -k /dev/shm | awk 'NR==2 {print $2}'`, "2048"},
		{"mounts", `grep -c ' /tmp tmpfs ' /proc/mounts; grep -c '^overlay / overlay ro' /proc/mounts`, "1\n1"},
		{"ulimit", `ulimit -n; ulimit -Hn`, "1000\n2000"},
		{"sysctl", `cat /proc/sys/net/core/somaxconn /proc/sys/kernel/shmmax`, "1024\n1234"},
		{"resolv.conf", `cat /etc/resolv.conf`, "nameserver 9.9.9.9\nsearch example.com\noptions ndots:2"},
		{"loopback only", `ls /sys/class/net 2>/dev/null; awk -F: 'NR>2 {print $1}' /proc/net/dev | tr -d ' '`, "lo"},
		{"no network", `wget -q -T 2 -O /dev/null http://1.1.1.1/ 2>&1 | grep -c -i unreachable`, "1"},
		{"groups", `id -G`, "0 10 123"},
		{"caps", `grep CapEff /proc/self/status | cut -f2`, fmt.Sprintf("%016x", uint64(kernel.DefaultCaps))},
	} {
		if got := run(t, c, "sh", "-c", tc.script); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}

	// exec --privileged has all capabilities.
	var priv syncBuf
	p, _, err := c.Exec(ExecSpec{Argv: []string{"sh", "-c", "grep CapEff /proc/self/status | cut -f2"}, Stdout: &priv, Stderr: &priv, Privileged: true})
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done
	all, _ := kernel.ContainerCaps(true, nil, nil)
	if got := strings.TrimSpace(priv.String()); got != fmt.Sprintf("%016x", uint64(all)) {
		t.Errorf("caps of a privileged exec: %s", got)
	}

	// The limit of processes: the shell gets no more than a few.
	if got := run(t, c, "sh", "-c", `for i in $(seq 20); do sleep 2 & done 2>&1 | grep -c -i 'fork'; wait`); got == "0" {
		t.Errorf("20 processes started with a limit of 12")
	}

	// --init: orphans do not stay as zombies of the main process.
	run(t, c, "sh", "-c", "sleep 0.1 &")
	time.Sleep(500 * time.Millisecond)
	if got := run(t, c, "sh", "-c", `grep -l '^State:.*Z' /proc/[0-9]*/status | wc -l`); got != "0" {
		t.Errorf("zombies: %s", got)
	}
	// ... and the main process ends by a signal it has no handler for.
	c.K.Signal(1, 15)
	select {
	case <-c.K.Done():
	case <-time.After(5 * time.Second):
		t.Error("SIGTERM did not end the main process")
	}
}

// TestHostNetwork checks docker run --network host: the ports that the
// container listens on are those of the host, and the loopback of the host is
// the container's.
func TestHostNetwork(t *testing.T) {
	store, im := alpine(t)
	host, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	go http.Serve(host, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "from the host") }))

	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	free.Close()

	var out syncBuf
	c := start(t, store, Spec{
		Image: im, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out,
		Cmd:         []string{"sh", "-c", fmt.Sprintf("while true; do echo in the container | nc -l -p %d; done", port)},
		HostNetwork: "127.0.0.1",
	})
	var body []byte
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			body, _ = io.ReadAll(conn)
			conn.Close()
			break
		}
	}
	if strings.TrimSpace(string(body)) != "in the container" {
		t.Errorf("the port of the container on the host: %q; output %q", body, out.String())
	}
	hostPort := host.Addr().(*net.TCPAddr).Port
	if got := run(t, c, "wget", "-q", "-O", "-", fmt.Sprintf("http://127.0.0.1:%d/", hostPort)); got != "from the host" {
		t.Errorf("the loopback of the host from the container: %q", got)
	}
}
