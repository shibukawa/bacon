package api

import (
	"maps"
	"strings"
)

// command returns the entrypoint and the command that the container runs. An
// entrypoint of the request also replaces the command of the image.
func (c *Ctr) command() (entrypoint, cmd []string) {
	im := &c.Image.Config.Config
	switch {
	case c.Config.Entrypoint != nil:
		return c.Config.Entrypoint, c.Config.Cmd
	case len(c.Config.Cmd) > 0:
		return im.Entrypoint, c.Config.Cmd
	}
	return im.Entrypoint, im.Cmd
}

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
	cfg.Entrypoint, cfg.Cmd = c.command()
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
