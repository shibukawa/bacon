package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/hostos"
)

// Closing the last window of an Android container puts it to sleep, as
// Android takes long to boot: the screen goes off (KEYCODE_SLEEP), then the
// container is paused (no CPU, its memory kept). bacon android view, run and
// adb wake it: unpaused, and the screen on (KEYCODE_WAKEUP). The label
// bacon.sleep=off keeps it running with no window.
const labelSleep = "bacon.sleep"

// viewersDir is where each viewer of container id holds a file locked, for
// the last one to know that it is (otherViewers).
func viewersDir(id string) string { return filepath.Join(openStore().Root, "viewers", id) }

// holdViewer marks this process as a viewer of container id until release.
func holdViewer(id string) (release func()) {
	dir := viewersDir(id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return func() {}
	}
	p := filepath.Join(dir, strconv.Itoa(os.Getpid()))
	f, err := hostos.OpenExclusive(p)
	if err != nil {
		return func() {}
	}
	return func() {
		f.Close()
		os.Remove(p)
	}
}

// otherViewers reports whether another process views container id: holds
// its file (holdViewer). Files that nobody holds are of viewers that ended
// without removing them, and go.
func otherViewers(id string) bool {
	dir := viewersDir(id)
	ents, _ := os.ReadDir(dir)
	others := false
	for _, e := range ents {
		p := filepath.Join(dir, e.Name())
		f, err := hostos.OpenExclusive(p)
		if errors.Is(err, hostos.ErrLocked) {
			others = true
			continue
		}
		if err == nil {
			f.Close()
			os.Remove(p)
		}
	}
	if !others {
		os.Remove(dir)
	}
	return others
}

// androidState is what bacon needs to know of a container to sleep or wake
// it.
type androidState struct {
	Id     string
	State  struct{ Running, Paused bool }
	Config struct {
		Labels map[string]string
	}
}

func getAndroidState(name string) (androidState, error) {
	var c androidState
	err := mustEngine().do("GET", "/containers/"+url.PathEscape(name)+"/json", nil, &c)
	return c, err
}

// androidSleep puts the container to sleep after its last window closed,
// unless another viewer has it, it is not running, or its label
// bacon.sleep is off.
func androidSleep(name string) {
	c, err := getAndroidState(name)
	if err != nil || !c.State.Running || c.State.Paused || container.LabelOff(c.Config.Labels[labelSleep]) || otherViewers(c.Id) {
		return
	}
	// The screen off first, so that Android is idle as a phone in a pocket
	// is when it stops: no frames, no input on the way.
	if _, err := androidOutput(name, "input", "keyevent", "KEYCODE_SLEEP"); err == nil {
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
			out, err := androidOutput(name, "dumpsys", "power")
			if err != nil || !strings.Contains(out, "mWakefulness=Awake") {
				break
			}
		}
	}
	if err := mustEngine().do("POST", "/containers/"+url.PathEscape(name)+"/pause", nil, nil); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %s did not go to sleep: %v\n", prog(), name, err)
		return
	}
	fmt.Fprintf(os.Stderr, "%s sleeps: bacon android view %s wakes it, bacon stop %s ends it\n", name, name, name)
}

// androidWake wakes the container if it sleeps (androidSleep): unpauses it
// and turns its screen on. It reports whether it did.
func androidWake(name string) (bool, error) {
	c, err := getAndroidState(name)
	if err != nil || !c.State.Paused {
		return false, err
	}
	if err := mustEngine().do("POST", "/containers/"+url.PathEscape(name)+"/unpause", nil, nil); err != nil {
		return false, err
	}
	androidOutput(name, "input", "keyevent", "KEYCODE_WAKEUP")
	return true, nil
}
