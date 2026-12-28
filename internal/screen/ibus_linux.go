//go:build linux && (amd64 || arm64)

package screen

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

// IBus's input context, over D-Bus (ime_linux.go): IBus's own bus, or its
// portal on the session bus, which Fcitx 5 serves too. Keys go to it
// (ProcessKeyEvent); its text comes back as signals (CommitText,
// UpdatePreeditText...).

const (
	ibusIC      = "org.freedesktop.IBus.InputContext"
	ibusRelease = 1 << 30 // IBUS_RELEASE_MASK, of ProcessKeyEvent's state
	ibusCaps    = 1 | 8   // IBUS_CAP_PREEDIT_TEXT | IBUS_CAP_FOCUS: the preedit is the client's to show
	ibusTimeout = time.Second
)

type ibus struct {
	conn *dbus.Conn
	obj  dbus.BusObject
	via  string // which bus, for the log
}

// openIBus makes an input context of IBus, whose signals go to signals.
func openIBus(signals chan<- *dbus.Signal) (*ibus, error) {
	var errs []error
	for _, a := range ibusAddresses() {
		ic, err := ibusOn(a.addr, a.via, "org.freedesktop.IBus", "/org/freedesktop/IBus", "org.freedesktop.IBus.CreateInputContext", signals)
		if err == nil {
			return ic, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", a.via, err))
	}
	if addr := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); addr != "" {
		ic, err := ibusOn(addr, "the portal on the session bus", "org.freedesktop.portal.IBus", "/org/freedesktop/IBus", "org.freedesktop.IBus.Portal.CreateInputContext", signals)
		if err == nil {
			return ic, nil
		}
		errs = append(errs, fmt.Errorf("the portal: %w", err))
	} else {
		errs = append(errs, errors.New("no session bus (DBUS_SESSION_BUS_ADDRESS)"))
	}
	return nil, errors.Join(errs...)
}

type ibusAddress struct{ addr, via string }

// ibusAddresses are where IBus's own bus may be: IBUS_ADDRESS, then the
// files that ibus-daemon writes for the display (Wayland's, then X's).
func ibusAddresses() []ibusAddress {
	if a := os.Getenv("IBUS_ADDRESS"); a != "" {
		return []ibusAddress{{a, "IBUS_ADDRESS"}}
	}
	id := machineID()
	if id == "" {
		return nil
	}
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	var out []ibusAddress
	for _, d := range ibusDisplays(os.Getenv("WAYLAND_DISPLAY"), os.Getenv("DISPLAY")) {
		f := filepath.Join(dir, "ibus", "bus", id+"-"+d)
		if a := ibusAddressFile(f); a != "" {
			out = append(out, ibusAddress{a, f})
		}
	}
	return out
}

// ibusDisplays are the ends of the names of ibus-daemon's files for the
// displays: "unix-wayland-0", "unix-0" (host "unix" when it is local).
func ibusDisplays(wayland, x string) []string {
	var out []string
	if wayland != "" {
		out = append(out, "unix-"+filepath.Base(wayland))
	}
	if host, rest, ok := strings.Cut(x, ":"); ok {
		num, _, _ := strings.Cut(rest, ".")
		if host == "" {
			host = "unix"
		}
		out = append(out, host+"-"+num)
	}
	return out
}

func machineID() string {
	for _, f := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		if b, err := os.ReadFile(f); err == nil {
			if s := strings.TrimSpace(string(b)); s != "" {
				return s
			}
		}
	}
	return ""
}

// ibusAddressFile reads IBUS_ADDRESS from a file of ibus-daemon's.
func ibusAddressFile(name string) string {
	f, err := os.Open(name)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if a, ok := strings.CutPrefix(sc.Text(), "IBUS_ADDRESS="); ok {
			return a
		}
	}
	return ""
}

func ibusOn(addr, via, dest string, path dbus.ObjectPath, create string, signals chan<- *dbus.Signal) (*ibus, error) {
	conn, err := dbus.Connect(addr)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var ic dbus.ObjectPath
	if err := conn.Object(dest, path).CallWithContext(ctx, create, 0, "bacon").Store(&ic); err != nil {
		conn.Close()
		return nil, err
	}
	b := &ibus{conn: conn, obj: conn.Object(dest, ic), via: via}
	if err := conn.AddMatchSignalContext(ctx, dbus.WithMatchObjectPath(ic), dbus.WithMatchInterface(ibusIC)); err != nil {
		conn.Close()
		return nil, err
	}
	if err := b.call("SetCapabilities", uint32(ibusCaps)); err != nil {
		conn.Close()
		return nil, err
	}
	conn.Signal(signals) // closed with conn
	return b, nil
}

func (b *ibus) call(method string, args ...any) error {
	ctx, cancel := context.WithTimeout(context.Background(), ibusTimeout)
	defer cancel()
	return b.obj.CallWithContext(ctx, ibusIC+"."+method, 0, args...).Err
}

// key gives IBus a key: its keysym, its Linux key code, X's state. It
// reports whether IBus took it.
func (b *ibus) key(keysym, code, state uint32, release bool) (bool, error) {
	if release {
		state |= ibusRelease
	}
	ctx, cancel := context.WithTimeout(context.Background(), ibusTimeout)
	defer cancel()
	var took bool
	err := b.obj.CallWithContext(ctx, ibusIC+".ProcessKeyEvent", 0, keysym, code, state).Store(&took)
	return took, err
}

func (b *ibus) close() {
	b.obj.Call("org.freedesktop.IBus.Service.Destroy", dbus.FlagNoReplyExpected)
	b.conn.Close()
}

// ibusText is the text of an IBusText, which comes as a variant of
// ("IBusText", attachments, text, attributes).
func ibusText(v any) string {
	if vv, ok := v.(dbus.Variant); ok {
		v = vv.Value()
	}
	if s, ok := v.([]any); ok && len(s) >= 3 {
		if t, ok := s[2].(string); ok {
			return t
		}
	}
	return ""
}
