//go:build windows

package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// cmdFork asks a running `tct serve` to fork one of its containers: the copy
// continues from the container's current state (processes, memory, files)
// and listens on its own ports.
func cmdFork(args []string) int {
	fs := flag.NewFlagSet("fork", flag.ExitOnError)
	host := fs.String("H", "", "daemon address (tcp://HOST:PORT; default $DOCKER_HOST or tcp://127.0.0.1:2375)")
	name := fs.String("name", "", "name of the new container")
	rm := fs.Bool("rm", false, "remove the new container when it exits")
	var ports, labels multiFlag
	fs.Var(&ports, "p", "publish [IP:]HOSTPORT:CONTAINERPORT in the copy (HOSTPORT 0 picks a free port)")
	fs.Var(&labels, "l", "set a label K=V on the copy")
	fs.Parse(args)
	if fs.NArg() != 1 {
		usage()
	}
	addr := *host
	if addr == "" {
		addr = os.Getenv("DOCKER_HOST")
	}
	if addr == "" {
		addr = "tcp://127.0.0.1:2375"
	}
	if !strings.HasPrefix(addr, "tcp://") {
		fmt.Fprintln(os.Stderr, "tct: fork: only tcp:// daemon addresses are supported")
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
	for _, p := range ports {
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
			fmt.Fprintln(os.Stderr, "tct: bad -p", p)
			return 125
		}
		if !strings.Contains(cp, "/") {
			cp += "/tcp"
		}
		req.HostConfig.PortBindings[cp] = append(req.HostConfig.PortBindings[cp], b)
	}
	for _, l := range labels {
		if req.Labels == nil {
			req.Labels = map[string]string{}
		}
		k, v, _ := strings.Cut(l, "=")
		req.Labels[k] = v
	}
	body, _ := json.Marshal(req)
	u := "http://" + strings.TrimPrefix(addr, "tcp://") + "/containers/" + url.PathEscape(fs.Arg(0)) + "/fork"
	if *name != "" {
		u += "?name=" + url.QueryEscape(*name)
	}
	cl := http.Client{Timeout: 5 * time.Minute}
	resp, err := cl.Post(u, "application/json", bytes.NewReader(body))
	if err != nil {
		fmt.Fprintln(os.Stderr, "tct: fork:", err)
		return 1
	}
	defer resp.Body.Close()
	var out struct {
		ID      string `json:"Id"`
		Message string `json:"message"`
		Ports   []struct {
			IP          string
			PrivatePort int
			PublicPort  int
			Type        string
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		fmt.Fprintln(os.Stderr, "tct: fork:", resp.Status)
		return 1
	}
	if resp.StatusCode != http.StatusCreated {
		fmt.Fprintln(os.Stderr, "tct: fork:", out.Message)
		return 1
	}
	fmt.Println(out.ID)
	for _, p := range out.Ports {
		fmt.Fprintf(os.Stderr, "%d/%s -> %s:%d\n", p.PrivatePort, p.Type, p.IP, p.PublicPort)
	}
	return 0
}
