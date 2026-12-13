//go:build windows

package api

import (
	"maps"
	"strings"
)

// effective returns the configuration as docker inspect shows it: what the
// create request left out comes from the image. c.Config stays as requested.
func (c *Ctr) effective() ContainerConfig {
	cfg, im := c.Config, &c.Image.Config.Config
	if cfg.User == "" {
		cfg.User = im.User
	}
	if cfg.WorkingDir == "" {
		cfg.WorkingDir = im.WorkingDir
	}
	if cfg.StopSignal == "" {
		cfg.StopSignal = im.StopSignal
	}
	// An entrypoint of the request also replaces the command of the image.
	if cfg.Entrypoint == nil {
		if len(cfg.Cmd) == 0 {
			cfg.Cmd = im.Cmd
		}
		cfg.Entrypoint = im.Entrypoint
	}
	cfg.Labels = merged(im.Labels, cfg.Labels)
	cfg.ExposedPorts = merged(im.ExposedPorts, cfg.ExposedPorts)
	cfg.Volumes = merged(im.Volumes, cfg.Volumes)
	cfg.Env = mergeEnv(im.Env, cfg.Env)
	return cfg
}

// merged returns the entries of both maps; those of over win.
func merged[V any](base, over map[string]V) map[string]V {
	out := make(map[string]V, len(base)+len(over))
	maps.Copy(out, base)
	maps.Copy(out, over)
	return out
}

// mergeEnv returns the variables of over and those of base it does not set.
func mergeEnv(base, over []string) []string {
	out := append([]string{}, over...)
	set := map[string]bool{}
	for _, kv := range over {
		k, _, _ := strings.Cut(kv, "=")
		set[k] = true
	}
	for _, kv := range base {
		if k, _, _ := strings.Cut(kv, "="); !set[k] {
			out = append(out, kv)
		}
	}
	return out
}
