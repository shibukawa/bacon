package image

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ErrUnauthorized is returned by Login when the registry refuses the login.
var ErrUnauthorized = errors.New("unauthorized")

// RegistryHost returns the host of a registry as docker login names it: a
// host, a URL, or "" for Docker Hub.
func RegistryHost(server string) string {
	s := server
	if u, err := url.Parse(s); err == nil && u.Host != "" {
		s = u.Host
	}
	s = strings.TrimSuffix(s, "/")
	switch s {
	case "", "docker.io", "index.docker.io", "registry-1.docker.io":
		return "registry-1.docker.io"
	}
	return s
}

// Login checks a login at a registry, as docker login asks the daemon to:
// the registry's /v2/ must answer with the credentials. An empty user with a
// secret is an identity token.
func Login(ctx context.Context, server, user, secret string) error {
	host := RegistryHost(server)
	c := newClient(ctx, Ref{Registry: host}, func(string) (string, string, error) { return user, secret, nil })
	base, err := c.base()
	if err != nil {
		return fmt.Errorf("login to %s: %w", host, err)
	}
	req, err := http.NewRequest("GET", base+"/v2/", nil)
	if err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		if errors.Is(err, ErrUnauthorized) {
			return fmt.Errorf("%w: login to %s failed: incorrect username or password", ErrUnauthorized, host)
		}
		return fmt.Errorf("login to %s: %w", host, err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: login to %s failed: incorrect username or password", ErrUnauthorized, host)
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("login to %s: %s", host, resp.Status)
	}
	// A registry that asks for no login takes any, as with Docker.
	return nil
}
