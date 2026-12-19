package api

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// The monitor starts, stops and removes the containers of a docker compose
// project together, in the order of depends_on, as docker compose does. It
// cannot create containers: a project comes back with docker compose up.

const projectLabel = "com.docker.compose.project"

// projectLevels returns the containers of a project in groups: each group
// needs only those of the groups before it. Services that need each other
// are in the last group.
func (d *Daemon) projectLevels(project string) ([][]*Ctr, error) {
	var ctrs []*Ctr
	for _, c := range d.list() {
		if c.Config.Labels[projectLabel] == project {
			ctrs = append(ctrs, c)
		}
	}
	if project == "" || len(ctrs) == 0 {
		return nil, notFound("no such project: " + project)
	}
	needs := map[*Ctr][]string{}
	services := map[string]bool{}
	for _, c := range ctrs {
		services[c.Service()] = true
		for s := range strings.SplitSeq(c.Config.Labels["com.docker.compose.depends_on"], ",") {
			if s, _, _ = strings.Cut(s, ":"); s != "" {
				needs[c] = append(needs[c], s)
			}
		}
	}
	var levels [][]*Ctr
	done := map[string]bool{}
	left := ctrs
	for len(left) > 0 {
		var now, later []*Ctr
		for _, c := range left {
			ready := !slices.ContainsFunc(needs[c], func(s string) bool { return services[s] && !done[s] && s != c.Service() })
			if ready {
				now = append(now, c)
			} else {
				later = append(later, c)
			}
		}
		if len(now) == 0 { // a circle
			now, later = later, nil
		}
		for _, c := range now {
			done[c.Service()] = true
		}
		slices.SortFunc(now, func(a, b *Ctr) int { return strings.Compare(a.Name, b.Name) })
		levels = append(levels, now)
		left = later
	}
	return levels, nil
}

// eachAtOnce runs f for the containers of a group at the same time.
func eachAtOnce(group []*Ctr, f func(*Ctr) error) error {
	var mu sync.Mutex
	var errs []error
	var wg sync.WaitGroup
	for _, c := range group {
		wg.Go(func() {
			if err := f(c); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s: %w", c.Name, err))
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// StartProject starts the containers of a project that do not run, those
// that others depend on first.
func (d *Daemon) StartProject(project string) error {
	levels, err := d.projectLevels(project)
	if err != nil {
		return err
	}
	var errs []error
	for _, group := range levels {
		errs = append(errs, eachAtOnce(group, func(c *Ctr) error { return c.Start() }))
	}
	return errors.Join(errs...)
}

// StopProject stops the containers of a project, those that others depend
// on last.
func (d *Daemon) StopProject(project string) error {
	levels, err := d.projectLevels(project)
	if err != nil {
		return err
	}
	for _, group := range slices.Backward(levels) {
		eachAtOnce(group, func(c *Ctr) error {
			c.Stop(c.StopTimeout(), 0)
			return nil
		})
	}
	return nil
}

// RestartProject stops the containers of a project and starts them again.
func (d *Daemon) RestartProject(project string) error {
	if err := d.StopProject(project); err != nil {
		return err
	}
	return d.StartProject(project)
}

// ProjectRemoved is what RemoveProject removed.
type ProjectRemoved struct {
	Containers, Networks, Volumes []string
}

// RemoveProject stops and removes the containers of a project and its
// networks, like docker compose down, and with volumes also its volumes
// (docker compose down -v).
func (d *Daemon) RemoveProject(project string, volumes bool) (ProjectRemoved, error) {
	out := ProjectRemoved{Containers: []string{}, Networks: []string{}, Volumes: []string{}}
	levels, err := d.projectLevels(project)
	if err != nil {
		return out, err
	}
	var errs []error
	var mu sync.Mutex
	for _, group := range slices.Backward(levels) {
		errs = append(errs, eachAtOnce(group, func(c *Ctr) error {
			if err := d.Remove(c, true); err != nil {
				return err
			}
			mu.Lock()
			out.Containers = append(out.Containers, c.Name)
			mu.Unlock()
			return nil
		}))
	}
	for _, n := range d.Networks() {
		if n.Project == project && !n.Builtin {
			if err := d.RemoveNetwork(n.ID); err != nil {
				errs = append(errs, fmt.Errorf("network %s: %w", n.Name, err))
			} else {
				out.Networks = append(out.Networks, n.Name)
			}
		}
	}
	if volumes {
		for _, v := range d.Volumes() {
			if v.Project == project {
				if err := d.RemoveVolume(v.Name); err != nil {
					errs = append(errs, fmt.Errorf("volume %s: %w", v.Name, err))
				} else {
					out.Volumes = append(out.Volumes, v.Name)
				}
			}
		}
	}
	slices.Sort(out.Containers)
	return out, errors.Join(errs...)
}
