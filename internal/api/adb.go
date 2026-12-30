package api

import (
	"errors"
	"maps"
	"net"
	"strconv"

	"github.com/shibukawa/bacon/internal/container"
)

// adbd listens on this port in an Android container (service.adb.tcp.port
// of the SDK's images), and bacon publishes it on the host's loopback so
// that the SDK's adb finds the container as it finds an emulator.
const adbPort = 5555

// LabelADB, set to off, keeps adbd's port from being published.
const LabelADB = "bacon.adb"

// emulatorHostPort is the HostPort of the binding that publishes adbd: the
// port is one of an emulator's, chosen when the container starts
// (freeEmulatorPortLocked).
const emulatorHostPort = "emulator"

// The SDK's emulators take a pair of ports each, the console's (even) and
// adb's (odd, the next): 5554 and 5555, then 5556 and 5557, up to 5584 and
// 5585. adb's server looks for emulators on those odd ports, and calls the
// one on 5555 emulator-5554.
const (
	firstEmulatorADB = 5555
	lastEmulatorADB  = 5585
)

// publishesADB reports whether the container publishes adbd's port itself:
// an Android container on a network, unless the label bacon.adb is off or
// the user publishes the port. Containers in containers do not: their adb
// would be the container's above.
func (c *Ctr) publishesADB() bool {
	if c.Image == nil || c.d != nil && c.d.parent != nil {
		return false
	}
	im := c.Image.Config.Config
	if !container.IsAndroid(im.Labels, im.Env) || container.LabelOff(c.Config.Labels[LabelADB]) {
		return false
	}
	_, set := c.Host.PortBindings[strconv.Itoa(adbPort)+"/tcp"]
	return !set
}

// withADB adds adbd's binding to bindings (portBindings) if the container
// publishes it (publishesADB): on the loopback only, as adbd lets anyone who
// reaches it in as root, without asking.
func (c *Ctr) withADB(bindings map[string][]PortBinding) map[string][]PortBinding {
	if !c.publishesADB() {
		return bindings
	}
	out := maps.Clone(bindings)
	if out == nil {
		out = map[string][]PortBinding{}
	}
	out[strconv.Itoa(adbPort)+"/tcp"] = []PortBinding{{HostIP: "127.0.0.1", HostPort: emulatorHostPort}}
	return out
}

// freeEmulatorPortLocked returns the first of the emulators' adb ports on
// host that nothing uses (no emulator of the SDK either: their console port,
// the one below, has to be free too) and no container has claimed. The
// caller holds d.mu.
func (d *Daemon) freeEmulatorPortLocked(host string) (string, error) {
	for p := firstEmulatorADB; p <= lastEmulatorADB; p += 2 {
		addr := net.JoinHostPort(host, strconv.Itoa(p))
		if _, used := d.ports[addr]; used {
			continue
		}
		if !portFree(net.JoinHostPort(host, strconv.Itoa(p-1))) || !portFree(addr) {
			continue
		}
		return addr, nil
	}
	return "", errors.New("all of the emulators' ports (5555 to 5585) are in use")
}

// portFree reports whether addr can be listened on now.
func portFree(addr string) bool {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return false
	}
	ln.Close()
	return true
}
