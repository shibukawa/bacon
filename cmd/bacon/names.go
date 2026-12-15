//go:build windows || darwin

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/localnames"
	"github.com/shibukawa/bacon/internal/monitor"
)

// cmdNames adds or removes the rule of the system for
// <container>.bacon.local (bacon install names, bacon uninstall names).
func cmdNames(args []string) int {
	if len(args) != 1 || args[0] != "install" && args[0] != "uninstall" {
		usage()
	}
	if !localnames.Elevated() {
		fmt.Fprintln(os.Stderr, "bacon: run this "+asAdmin)
		return 1
	}
	if err := localnames.Register(args[0] == "install"); err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 1
	}
	if args[0] == "install" {
		fmt.Printf("%s now asks bacon serve for names that end in .%s. Turn the names on in the settings of the monitor: bacon ui\n", systemName, localnames.Domain)
	}
	return 0
}

// services lists the running containers for the names.
func services(d *api.Daemon) []localnames.Service {
	var out []localnames.Service
	for _, c := range d.Containers() {
		i := c.Info()
		if i.State != "running" {
			continue
		}
		s := localnames.Service{Name: i.Name, Project: i.Project, Service: i.Service}
		s.Port, _ = strconv.Atoi(c.Config.Labels["bacon.port"])
		for _, p := range c.Published() {
			if p.Proto == "tcp" {
				s.Ports = append(s.Ports, localnames.Port{Container: p.Container, Host: localnames.HostPort(p.Host, p.HostPort)})
			}
		}
		out = append(out, s)
	}
	return out
}

type namesFeature struct{ n *localnames.Names }

func (f namesFeature) Status() monitor.FeatureStatus {
	s := f.n.Status()
	return monitor.FeatureStatus{
		Name: "names", Title: "Names for containers (." + localnames.Domain + ")", State: s.State, Detail: s.Detail, Admin: true,
		About: "Running containers with a published port get an address like http://NAME." + localnames.Domain + "/ on this machine. " +
			systemName + " asks bacon for these names after a rule was added to its name resolution, which takes an administrator once.",
	}
}

func (f namesFeature) Set(ctx context.Context, on bool) error { return f.n.Set(ctx, on) }

type httpsFeature struct{ n *localnames.Names }

func (f httpsFeature) Status() monitor.FeatureStatus {
	s := f.n.HTTPSStatus()
	return monitor.FeatureStatus{
		Name: "https", Title: "HTTPS for the names", State: s.State, Detail: s.Detail,
		Note: trustNote,
		About: "The names also answer at https://NAME." + localnames.Domain + "/. bacon makes a certificate authority for this that can only sign names below ." +
			localnames.Domain + ", and " + systemName + " trusts it for you alone. Turning this off ends the trust and deletes the authority.",
	}
}

func (f httpsFeature) Set(ctx context.Context, on bool) error { return f.n.SetHTTPS(ctx, on) }

// namesFeatures returns the names for containers and their HTTPS for the
// settings page, and starts what was on when the last bacon serve ended.
func namesFeatures(d *api.Daemon) []monitor.Feature {
	root := d.Store.Root
	n := &localnames.Names{
		List:      func() []localnames.Service { return services(d) },
		Save:      func(on bool) error { return changeSettings(root, func(s *settings) { s.Names = on }) },
		Dir:       filepath.Join(root, "names"),
		SaveHTTPS: func(on bool) error { return changeSettings(root, func(s *settings) { s.HTTPS = on }) },
		Admin:     namesAdmin,
	}
	set := loadSettings(root)
	if set.Names {
		n.Start()
		if s := n.Status(); s.State != "on" {
			fmt.Fprintf(os.Stderr, "bacon: the names for containers (.%s) do not work: %s\n", localnames.Domain, s.Detail)
		}
	}
	if set.HTTPS {
		n.StartHTTPS()
		if s := n.HTTPSStatus(); s.State != "on" {
			fmt.Fprintf(os.Stderr, "bacon: HTTPS for the names does not work: %s\n", s.Detail)
		}
	}
	return []monitor.Feature{namesFeature{n}, httpsFeature{n}}
}
