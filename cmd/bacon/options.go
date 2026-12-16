package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/monitor"
	"github.com/shibukawa/bacon/internal/otlp"
	"github.com/shibukawa/bacon/internal/pcache"
)

// The options are settings of bacon serve with values. The settings page
// changes them, and settings.json keeps them for the next bacon serve.

const forNewContainers = "For containers that start from now on"

// applySettings makes the daemon use the kept options. forward is the
// -otlp flag, which comes first.
func applySettings(d *api.Daemon, root, forward string) {
	s := loadSettings(root)
	d.SetPublishAll(s.PublishAll)
	if forward == "" {
		forward = s.Traces
	}
	d.SetForwardTo(forward)
	if s.PageCacheMB != nil {
		pcache.SetDefaultSize(*s.PageCacheMB)
	}
}

func serveOptions(d *api.Daemon, root, forwardFlag string) []monitor.Option {
	return []monitor.Option{publishOption{d, root}, traceOption{d, root, forwardFlag}, cacheOption{root}}
}

func onOff(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// publishOption: ports on all addresses.
type publishOption struct {
	d    *api.Daemon
	root string
}

func (o publishOption) Status() monitor.OptionStatus {
	return monitor.OptionStatus{
		Name: "publish-all", Title: "Ports on all addresses", Kind: "switch", Value: onOff(o.d.PublishAll()),
		About: "Published ports without an address (-p 8080:80) listen on all addresses of this machine, as with Docker, " +
			"so that other machines on the network, such as a phone, can reach them. Off: only this machine can (127.0.0.1).",
		Applies: forNewContainers + "; running ones keep their ports until they start again",
	}
}

func (o publishOption) Set(v string) error {
	if v != "0" && v != "1" {
		return errors.New("the value is 1 or 0")
	}
	if err := changeSettings(o.root, func(s *settings) { s.PublishAll = v == "1" }); err != nil {
		return err
	}
	o.d.SetPublishAll(v == "1")
	return nil
}

// traceOption: where traces go as well.
type traceOption struct {
	d    *api.Daemon
	root string
	flag string // bacon serve -otlp
}

func (o traceOption) Status() monitor.OptionStatus {
	st := monitor.OptionStatus{
		Name: "traces", Title: "Send traces also to", Kind: "text", Value: o.d.ForwardTo(), Hint: "http://127.0.0.1:4318",
		About:   "An OpenTelemetry collector or a tool like Jaeger on this machine that gets the traces of the containers as well (OTLP over HTTP). Empty: none.",
		Applies: forNewContainers,
	}
	if o.flag != "" {
		st.Fixed = "Set with bacon serve -otlp"
	}
	return st
}

func (o traceOption) Set(v string) error {
	if v != "" {
		if _, err := otlp.ForwardURL(v); err != nil {
			return err
		}
	}
	if err := changeSettings(o.root, func(s *settings) { s.Traces = v }); err != nil {
		return err
	}
	o.d.SetForwardTo(v)
	return nil
}

// cacheOption: the size of the shared page cache.
type cacheOption struct{ root string }

const maxCacheMB = 64 << 10

func (o cacheOption) Status() monitor.OptionStatus {
	mb := pcache.DefaultMB
	if s := loadSettings(o.root); s.PageCacheMB != nil {
		mb = *s.PageCacheMB
	}
	st := monitor.OptionStatus{
		Name: "page-cache", Title: "Shared page cache", Kind: "number", Value: strconv.Itoa(mb), Hint: "MB",
		About: "Memory that containers share for the unchanged files of their images, such as programs and libraries. " +
			"0 turns it off.",
		Applies: "When bacon serve starts again with no container running",
	}
	if os.Getenv("BACON_PAGECACHE_MB") != "" {
		st.Fixed = "Set with the variable BACON_PAGECACHE_MB"
	}
	return st
}

func (o cacheOption) Set(v string) error {
	mb, err := strconv.Atoi(v)
	if err != nil || mb < 0 || mb > maxCacheMB || mb > 0 && mb < 2 {
		return fmt.Errorf("the size is 0 (off) or from 2 to %d MB", maxCacheMB)
	}
	return changeSettings(o.root, func(s *settings) { s.PageCacheMB = &mb })
}
