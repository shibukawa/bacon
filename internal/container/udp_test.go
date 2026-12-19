package container

import (
	"archive/tar"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/whptest"
)

// A published UDP port gets datagrams from the host, and the answers go back
// to the sender. The container sees them come from the host's gateway
// address, as with published TCP ports.
func TestPublishUDP(t *testing.T) {
	whptest.Need(t)
	exe := filepath.Join(t.TempDir(), "udpecho")
	cmd := exec.Command("go", "build", "-o", exe, ".")
	cmd.Dir = filepath.Join("..", "..", "testdata", "udpecho")
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cannot build test binary: %v\n%s", err, out)
	}
	bin, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	im := &image.Image{}
	diff, _, err := store.AddLayer(func(w io.Writer) error {
		tw := tar.NewWriter(w)
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "udpecho", Mode: 0o755, Size: int64(len(bin))}); err != nil {
			return err
		}
		if _, err := tw.Write(bin); err != nil {
			return err
		}
		return tw.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	im.Config.RootFS.DiffIDs = []string{diff}

	var out syncBuf
	c, err := Create(store, testID(), Spec{
		Image: im, Cmd: []string{"/udpecho"}, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out,
		PublishUDP: map[uint16]string{5353: "127.0.0.1:0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Remove()
	defer c.Close()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	var addr string
	for end := time.Now().Add(20 * time.Second); addr == ""; {
		if time.Now().After(end) {
			t.Fatalf("not published (output %q)", out.String())
		}
		time.Sleep(50 * time.Millisecond)
		_, udp := c.K.NetConfig().PublishedAddrs()
		addr = udp[5353]
	}
	conn, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	gw := c.K.NetConfig().Gateway.String()
	for _, msg := range []string{"one", "two"} {
		if _, err := conn.Write([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 256)
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatalf("%s: %v (output %q)", msg, err, out.String())
		}
		if got := string(buf[:n]); got != msg+" from "+gw {
			t.Errorf("answer %q, want %q", got, msg+" from "+gw)
		}
	}
	if strings.Contains(out.String(), "error") {
		t.Errorf("output %q", out.String())
	}
}
