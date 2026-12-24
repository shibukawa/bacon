package screen

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/shibukawa/bacon/internal/lockdown"
)

// TestConfinedScreen serves a screen from a process confined as that of a
// container (lockdown.Prepare), to viewers outside of it: one after another
// and two at once, each of which gets the frame's pixels and sends a touch.
// The process of another container cannot open the screen.
func TestConfinedScreen(t *testing.T) {
	if os.Getenv("BACON_SCREEN_CONFINED") != "" {
		confinedScreen(t)
		return
	}
	if name := os.Getenv("BACON_SCREEN_INTRUDER"); name != "" {
		c, err := Dial(name)
		if err == nil {
			c.Close()
			t.Fatal("another container's process has the screen")
		}
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Fatalf("Dial: %v, not access denied", err)
		}
		return
	}
	t.Setenv("BACON_LOCKDOWN", "")
	root := t.TempDir()
	name := fmt.Sprintf("com.github.shibukawa.bacon.screen.confined.%d", os.Getpid())
	cmd := exec.Command(os.Args[0], "-test.run=^TestConfinedScreen$", "-test.v")
	cmd.Env = append(os.Environ(), "BACON_SCREEN_CONFINED="+name)
	done, err := lockdown.Prepare(cmd, lockdown.Process{Root: root, Write: []string{filepath.Join(root, "containers", "c")}})
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan string, 1)
	stdin, _ := cmd.StdinPipe()
	go func() {
		b, err := cmd.CombinedOutput()
		out <- fmt.Sprintf("%s %v", b, err)
	}()
	defer func() {
		stdin.Close()
		select {
		case o := <-out:
			for _, want := range []string{"touch 1\n", "touch 2\n", "touch 3\n", "--- PASS"} {
				if !strings.Contains(o, want) {
					t.Errorf("screen: no %q in %s", want, o)
				}
			}
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
			t.Error("the screen did not end")
		}
	}()
	time.Sleep(100 * time.Millisecond)
	done()
	var c *Client
	for end := time.Now().Add(10 * time.Second); ; {
		if c, err = Dial(name); err == nil {
			break
		}
		if time.Now().After(end) {
			stdin.Close()
			t.Fatalf("Dial: %v; screen: %s", err, <-out)
		}
		time.Sleep(20 * time.Millisecond)
	}
	look := func(c *Client, n int) {
		t.Helper()
		var surf uintptr
		for surf == 0 {
			switch m := c.Next().(type) {
			case Added:
				surf = m.Surface
			case Closed:
				t.Fatalf("viewer %d: closed", n)
			}
		}
		defer Release(surf)
		base, size := Memory(surf)
		if base == 0 || size < 256*32 {
			t.Fatalf("viewer %d: memory %#x %d", n, base, size)
		}
		if px := pixels(base, 256*32/4)[0]; px != 0xff123456 {
			t.Fatalf("viewer %d: pixel %#x", n, px)
		}
		if err := c.Input(Event{Kind: TouchDown, X: int32(n)}); err != nil {
			t.Fatal(err)
		}
	}
	look(c, 1)
	c.Close()
	a, err := Dial(name)
	if err != nil {
		t.Fatalf("Dial again: %v", err)
	}
	defer a.Close()
	b, err := Dial(name)
	if err != nil {
		t.Fatalf("Dial a third time: %v", err)
	}
	defer b.Close()
	look(a, 2)
	look(b, 3)

	other := exec.Command(os.Args[0], "-test.run=^TestConfinedScreen$", "-test.v")
	other.Env = append(os.Environ(), "BACON_SCREEN_INTRUDER="+name)
	done, err = lockdown.Prepare(other, lockdown.Process{Root: root, Write: []string{filepath.Join(root, "containers", "other")}})
	if err != nil {
		t.Fatal(err)
	}
	o, err := other.CombinedOutput()
	done()
	if err != nil || !strings.Contains(string(o), "--- PASS") {
		t.Errorf("another container: %v: %s", err, o)
	}
	time.Sleep(100 * time.Millisecond) // for the touches to get there
}

// confinedScreen is the screen of TestConfinedScreen, until its input ends.
func confinedScreen(t *testing.T) {
	if !lockdown.Confined() {
		t.Fatal("not confined")
	}
	s := NewServer(Mode{Width: 64, Height: 32, DPI: 160, Refresh: 60})
	s.OnInput = func(e Event) { fmt.Printf("touch %d\n", e.X) }
	if err := s.Listen(os.Getenv("BACON_SCREEN_CONFINED")); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	buf, err := NewBuffer(64, 32, 256, 256*32)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Free()
	px := pixels(buf.Host, 256*32/4)
	for i := range px {
		px[i] = 0xff123456
	}
	s.Show(&Frame{Buffer: buf, Format: XRGB8888, Width: 64, Height: 32, Pitch: 256})
	os.Stdin.Read(make([]byte, 1)) // until the test ends
}
