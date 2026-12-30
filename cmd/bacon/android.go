package main

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/screen"
)

// cmdAndroid is bacon android: run makes, starts and shows the emulator;
// view shows the screen of a container that
// has one (--device /dev/dri/card0); key presses its hardware buttons and
// rotate turns it, as the viewer's Device menu does; location says where it
// is, as the viewer's map does; install, launch and
// logcat do what adb's install, shell monkey and logcat do; adb runs the
// SDK's adb on the container's adbd; pull makes the image from Google's and
// AOSP's downloads.
func cmdAndroid(args []string) int {
	usage := func() int {
		fmt.Fprintln(os.Stderr, "Usage:  bacon android run [-d] [--name NAME] [IMAGE]   (pulls, starts and shows android:17)\n        bacon android view CONTAINER\n        bacon android key CONTAINER KEY... (power, volume-up, volume-down, back, home, overview; --long)\n        bacon android rotate CONTAINER left|right|0|90|180|270\n        bacon android location CONTAINER [host | LATITUDE LONGITUDE [ALTITUDE]]\n        bacon android pull [--accept-license] [--play] [17|16|14]\n        bacon android install [--launch] CONTAINER APK...\n        bacon android launch CONTAINER PACKAGE\n        bacon android logcat [-p PACKAGE] CONTAINER [LOGCAT ARGS...]\n        bacon android adb CONTAINER [ADB ARGS...]   (the SDK's adb on the container's adbd)")
		return 2
	}
	if len(args) == 0 {
		return usage()
	}
	switch args[0] {
	case "run":
		return androidRun(args[1:])
	case "view":
		return androidView(args[1:])
	case "key":
		return androidKey(args[1:])
	case "rotate":
		return androidRotate(args[1:])
	case "location":
		return androidLocation(args[1:])
	case "pull":
		return androidPull(args[1:])
	case "install":
		return androidInstall(args[1:])
	case "launch":
		return androidLaunch(args[1:])
	case "logcat":
		return androidLogcat(args[1:])
	case "adb":
		return androidADB(args[1:])
	}
	return usage()
}

// androidScreen finds the screen of a container: its ID and its service.
func androidScreen(name string) (id, service string, err error) {
	var c struct{ Id string }
	if err := mustEngine().do("GET", "/containers/"+url.PathEscape(name)+"/json", nil, &c); err != nil {
		return "", "", err
	}
	return c.Id, screen.ServiceName(c.Id), nil
}

func screenErr(name string, err error) int {
	switch err {
	case screen.ErrNoScreen:
		fmt.Fprintf(os.Stderr, "%s: container %s has no screen (it needs --device /dev/dri/card0 and to be running)\n", prog(), name)
		return 1
	case screen.ErrUnsupported:
		fmt.Fprintf(os.Stderr, "%s: no viewer on this system yet (macOS, Windows and Linux only)\n", prog())
		return 1
	}
	return fail(err)
}

func androidView(args []string) int {
	fs := newFlags("android view")
	parseFlags(fs, "android view", args, "CONTAINER")
	if fs.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "%s android view requires 1 argument.\n", prog())
		return 1
	}
	name := fs.Arg(0)
	id, svc, err := androidScreen(name)
	if err != nil {
		return fail(err)
	}
	if _, err := androidWake(name); err != nil {
		return fail(err)
	}
	release := holdViewer(id)
	defer release()
	logFile := openViewerLog()
	if logFile != nil {
		defer logFile.Close()
	}
	shutdown := false
	var closed sync.Once
	onClose := func() {
		closed.Do(func() {
			if !shutdown {
				release()
				androidSleep(name)
			}
		})
	}
	o := screen.Options{
		OnClose:  onClose,
		Log:      logFile,
		OnRotate: func(r int) { setAndroidRotation(name, r) },
		OnShutdown: func() {
			shutdown = true
			if err := mustEngine().do("POST", "/containers/"+url.PathEscape(name)+"/kill", nil, nil); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", prog(), err)
			}
		},
	}
	printDevices(name, svc)
	if err := screen.View(svc, "bacon: "+name, o); err != nil {
		return screenErr(name, err)
	}
	onClose()
	return 0
}

// viewerLogMax is how large viewer.log grows before it is viewer.log.1.
const viewerLogMax = 1 << 20

// openViewerLog opens viewer.log in BACON_HOME, where the viewers write what
// they do with the input methods and the clipboards (not what is typed or
// copied), for when they do not do it. nil if it cannot be.
func openViewerLog() *os.File {
	p := filepath.Join(openStore().Root, "viewer.log")
	if st, err := os.Stat(p); err == nil && st.Size() > viewerLogMax {
		os.Rename(p, p+".1")
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil
	}
	return f
}

// androidKeys are the names of the hardware buttons.
var androidKeys = map[string]uint16{
	"power": screen.KeyPower, "volume-up": screen.KeyVolumeUp, "volume-down": screen.KeyVolumeDown,
	"back": screen.KeyBack, "home": screen.KeyHome, "overview": screen.KeyAppSelect,
}

func androidKey(args []string) int {
	fs := newFlags("android key")
	long := fs.Bool("long", false, "hold each key for a long press (1.5 s)")
	parseFlags(fs, "android key", args, "CONTAINER KEY...")
	if fs.NArg() < 2 {
		fmt.Fprintf(os.Stderr, "%s android key requires at least 2 arguments.\n", prog())
		return 1
	}
	var codes []uint16
	for _, k := range fs.Args()[1:] {
		c, ok := androidKeys[strings.ToLower(k)]
		if !ok {
			fmt.Fprintf(os.Stderr, "%s: unknown key %q (power, volume-up, volume-down, back, home, overview)\n", prog(), k)
			return 1
		}
		codes = append(codes, c)
	}
	name := fs.Arg(0)
	_, svc, err := androidScreen(name)
	if err != nil {
		return fail(err)
	}
	c, err := screen.Dial(svc)
	if err != nil {
		return screenErr(name, err)
	}
	defer c.Close()
	for i, code := range codes {
		if i > 0 {
			time.Sleep(200 * time.Millisecond) // presses, not a chord
		}
		if err := c.Input(screen.Event{Kind: screen.KeyDown, Code: code}); err != nil {
			return fail(err)
		}
		if *long {
			time.Sleep(1500 * time.Millisecond)
		}
		if err := c.Input(screen.Event{Kind: screen.KeyUp, Code: code}); err != nil {
			return fail(err)
		}
	}
	return 0
}

func androidRotate(args []string) int {
	fs := newFlags("android rotate")
	parseFlags(fs, "android rotate", args, "CONTAINER left|right|0|90|180|270")
	if fs.NArg() != 2 {
		fmt.Fprintf(os.Stderr, "%s android rotate requires 2 arguments.\n", prog())
		return 1
	}
	name := fs.Arg(0)
	_, svc, err := androidScreen(name)
	if err != nil {
		return fail(err)
	}
	c, err := screen.Dial(svc)
	if err != nil {
		return screenErr(name, err)
	}
	defer c.Close()
	r := c.Rotation
	switch to := strings.ToLower(fs.Arg(1)); to {
	case "left":
		r = (r + 1) % 4
	case "right":
		r = (r + 3) % 4
	default:
		deg, err := strconv.Atoi(to)
		if err != nil || deg%90 != 0 {
			fmt.Fprintf(os.Stderr, "%s: rotate to left, right, 0, 90, 180 or 270 (degrees counterclockwise)\n", prog())
			return 1
		}
		r = (deg/90%4 + 4) % 4
	}
	if err := setAndroidRotation(name, r); err != nil {
		return fail(err)
	}
	if err := c.Rotate(r); err != nil {
		return fail(err)
	}
	return 0
}

// androidLocation says where the device is (degrees, and meters above the
// sea), or that it is where the host is (host); without either, it tells
// where it is.
func androidLocation(args []string) int {
	fs := newFlags("android location")
	parseFlags(fs, "android location", args, "CONTAINER [host | LATITUDE LONGITUDE [ALTITUDE]]")
	if fs.NArg() < 1 || fs.NArg() > 4 {
		fmt.Fprintf(os.Stderr, "%s android location requires a container, and host or a latitude and a longitude.\n", prog())
		return 1
	}
	name := fs.Arg(0)
	_, svc, err := androidScreen(name)
	if err != nil {
		return fail(err)
	}
	c, err := screen.Dial(svc)
	if err != nil {
		return screenErr(name, err)
	}
	defer c.Close()
	switch {
	case fs.NArg() == 1:
		fmt.Println(describeLocation(c.Location))
		return 0
	case fs.NArg() == 2 && strings.EqualFold(fs.Arg(1), "host"):
		return failIf(c.SetLocation(screen.Location{Host: true}))
	case fs.NArg() == 2:
		break
	default:
		var v [3]float64
		for i := 1; i < fs.NArg(); i++ {
			if v[i-1], err = strconv.ParseFloat(fs.Arg(i), 64); err != nil {
				break
			}
		}
		if err == nil && v[0] >= -90 && v[0] <= 90 && v[1] >= -180 && v[1] <= 180 {
			return failIf(c.SetLocation(screen.Location{Known: true, Lat: v[0], Lon: v[1], Alt: v[2]}))
		}
	}
	fmt.Fprintf(os.Stderr, "%s: a location is host, or a latitude (-90...90) and a longitude (-180...180) in degrees, and an altitude in meters\n", prog())
	return 1
}

func failIf(err error) int {
	if err != nil {
		return fail(err)
	}
	return 0
}

// describeLocation is where the device is, for people.
func describeLocation(l screen.Location) string {
	where := "not known yet"
	if l.Known {
		where = fmt.Sprintf("%.6f, %.6f, %.0f m", l.Lat, l.Lon, l.Alt)
	}
	if l.Host {
		return "the host's: " + where
	}
	return where
}

// setAndroidRotation tells Android how the device is turned: the rotation
// of the display that apps get unless they ask for another, with the
// accelerometer's off (there is none).
func setAndroidRotation(name string, r int) error {
	sh := fmt.Sprintf("settings put system accelerometer_rotation 0; settings put system user_rotation %d", r)
	cfg := api.ExecConfig{Cmd: []string{"/system/bin/sh", "-c", sh}}
	e := mustEngine()
	var created struct{ Id string }
	if err := e.do("POST", "/containers/"+url.PathEscape(name)+"/exec", cfg, &created); err != nil {
		return err
	}
	return e.do("POST", "/exec/"+created.Id+"/start", map[string]any{"Detach": true}, nil)
}

// printDevices prints what the device has of the host's devices, as its
// screen says: what bacon found when it started.
func printDevices(name, svc string) {
	c, err := screen.Dial(svc)
	if err != nil {
		return // View says why
	}
	c.Close()
	if len(c.Devices) == 0 {
		return
	}
	fmt.Fprintf(os.Stderr, "%s has:\n", name)
	for _, d := range c.Devices {
		fmt.Fprintln(os.Stderr, "  "+d)
	}
	printADB(name)
}
