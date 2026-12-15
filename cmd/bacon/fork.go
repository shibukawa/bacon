package main

import (
	"fmt"
	"net/url"
	"os"
	"strings"
)

// cmdFork asks bacon serve to fork one of its containers: the copy continues
// from the container's current state (processes, memory, files) and listens
// on its own ports.
func cmdFork(args []string) int {
	fs := newFlags("fork")
	name := fs.String("name", "", "name of the new container")
	rm := fs.Bool("rm", false, "remove the new container when it exits")
	ports := fs.StringArrayP("publish", "p", nil, "publish [IP:]HOSTPORT:CONTAINERPORT in the copy (HOSTPORT 0 picks a free port)")
	labels := fs.StringArrayP("label", "l", nil, "set a label K=V on the copy")
	parseFlags(fs, "fork", args, "[OPTIONS] CONTAINER")
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "bacon fork requires exactly 1 argument.")
		return 125
	}
	type binding struct {
		HostIP   string `json:"HostIp"`
		HostPort string `json:"HostPort"`
	}
	var req struct {
		Labels     map[string]string `json:"Labels,omitempty"`
		HostConfig struct {
			PortBindings map[string][]binding `json:"PortBindings,omitempty"`
			AutoRemove   bool                 `json:"AutoRemove"`
		} `json:"HostConfig"`
	}
	req.HostConfig.AutoRemove = *rm
	req.HostConfig.PortBindings = map[string][]binding{}
	for _, p := range *ports {
		parts := strings.Split(p, ":")
		var b binding
		var cp string
		switch len(parts) {
		case 1:
			b.HostPort, cp = parts[0], parts[0]
		case 2:
			b.HostPort, cp = parts[0], parts[1]
		case 3:
			b.HostIP, b.HostPort, cp = parts[0], parts[1], parts[2]
		default:
			fmt.Fprintln(os.Stderr, "bacon: bad -p", p)
			return 125
		}
		if !strings.Contains(cp, "/") {
			cp += "/tcp"
		}
		req.HostConfig.PortBindings[cp] = append(req.HostConfig.PortBindings[cp], b)
	}
	for _, l := range *labels {
		if req.Labels == nil {
			req.Labels = map[string]string{}
		}
		k, v, _ := strings.Cut(l, "=")
		req.Labels[k] = v
	}
	path := "/containers/" + url.PathEscape(fs.Arg(0)) + "/fork"
	if *name != "" {
		path += "?name=" + url.QueryEscape(*name)
	}
	var out struct {
		ID    string `json:"Id"`
		Ports []struct {
			IP          string
			PrivatePort int
			PublicPort  int
			Type        string
		}
	}
	if err := mustEngine().do("POST", path, req, &out); err != nil {
		return fail(err)
	}
	fmt.Println(out.ID)
	for _, p := range out.Ports {
		fmt.Fprintf(os.Stderr, "%d/%s -> %s:%d\n", p.PrivatePort, p.Type, p.IP, p.PublicPort)
	}
	return 0
}
