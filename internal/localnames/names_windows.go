package localnames

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

// Status is how the settings page shows the names.
type Status struct {
	State  string // on, off, waiting (for the user to answer Windows) or error
	Detail string
}

// Names runs the DNS server and the router, and has the rule registered with
// Windows that makes it ask them.
type Names struct {
	// List returns the running containers.
	List func() []Service
	// Save keeps the choice for the next tct serve. It may be nil.
	Save func(on bool) error
	// Admin runs this program as administrator with the arguments "names
	// install" or "names uninstall", which Windows asks the user about, and
	// waits for it.
	Admin func(args ...string) error

	// For tests; the zero values are those of Windows.
	DNSAddr, WebAddr string
	Rule             func() (Rule, error)
	Resolves         func() bool

	mu       sync.Mutex
	on       bool
	dns      *DNS
	web      net.Listener
	failed   error // why the servers do not listen although the names are on
	pending  bool  // Windows is asking the user
	resolved bool  // the last answer of Resolves, and when
	checked  time.Time
}

func (n *Names) rule() (Rule, error) {
	if n.Rule != nil {
		return n.Rule()
	}
	return ReadRule(Domain)
}

// resolves reports whether the system finds a name. That is what counts: a
// rule may be there and still be ignored.
func (n *Names) resolves() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if time.Since(n.checked) < 3*time.Second {
		return n.resolved
	}
	if n.Resolves != nil {
		n.resolved = n.Resolves()
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", "check."+Domain)
		cancel()
		n.resolved = err == nil && len(ips) > 0 && ips[0].Unmap().String() == Loopback
	}
	n.checked = time.Now()
	return n.resolved
}

func (n *Names) listenLocked() error {
	if n.dns != nil {
		return nil
	}
	dnsAddr, webAddr := n.DNSAddr, n.WebAddr
	if dnsAddr == "" {
		dnsAddr, webAddr = Loopback+":53", Loopback+":80"
	}
	dns, err := ServeDNS(dnsAddr, netip.MustParseAddr(Loopback))
	if err != nil {
		return err
	}
	web, err := net.Listen("tcp", webAddr)
	if err != nil {
		dns.Close()
		return err
	}
	n.dns, n.web = dns, web
	go (&http.Server{Handler: &Router{List: n.List}, ReadHeaderTimeout: 10 * time.Second}).Serve(web)
	return nil
}

func (n *Names) closeLocked() {
	if n.dns != nil {
		n.dns.Close()
		n.web.Close()
		n.dns, n.web = nil, nil
	}
}

// Start is for the beginning of tct serve if the names were on when the last
// one ended. Problems show in Status.
func (n *Names) Start() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.on = true
	n.failed = n.listenLocked()
}

// Close ends the servers. The rule stays, for the next tct serve.
func (n *Names) Close() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.closeLocked()
}

const byHand = "in a terminal opened as administrator: tct names "

func (n *Names) Status() Status {
	n.mu.Lock()
	on, pending, failed := n.on, n.pending, n.failed
	n.mu.Unlock()
	if pending {
		return Status{"waiting", "Windows asks for an administrator. Its question may wait in the taskbar."}
	}
	rule, err := n.rule()
	switch {
	case !on && len(rule.Servers) > 0:
		return Status{"off", "Windows still has the rule for ." + Domain + ". Remove it by turning this on and off, or " + byHand + "uninstall"}
	case !on:
		return Status{"off", ""}
	case failed != nil:
		return Status{"error", "tct cannot listen for the names: " + failed.Error()}
	case err != nil:
		return Status{"error", "The rules of Windows cannot be read: " + err.Error()}
	case len(rule.Servers) == 0:
		return Status{"error", "Windows has no rule for ." + Domain + ". Turn this on again, or " + byHand + "install"}
	case !slices.Equal(rule.Servers, []string{Loopback}):
		return Status{"error", "The rule of Windows sends ." + Domain + " to " + strings.Join(rule.Servers, ", ") + " and not to " + Loopback + ". Turn this on again."}
	case !n.resolves():
		d := "Windows has the rule, but does not find the names."
		if rule.Policy {
			d += " This PC gets rules from Group Policy, and Windows then ignores rules like this one."
		}
		return Status{"error", d}
	}
	return Status{"on", "http://NAME." + Domain + "/ opens the published port of the running container NAME. http://" + Domain + "/ lists them."}
}

// admin runs the program as administrator. If ctx ends first it returns, and
// what the user answers later still happens.
func (n *Names) admin(ctx context.Context, verb string) error {
	n.mu.Lock()
	if n.pending {
		n.mu.Unlock()
		return errors.New("Windows still waits for the answer to its question")
	}
	n.pending = true
	n.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		err := n.Admin("names", verb)
		n.mu.Lock()
		n.pending, n.checked = false, time.Time{}
		n.mu.Unlock()
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Set turns the names on or off. If the rule of Windows has to change it
// waits for the user to answer Windows' question.
func (n *Names) Set(ctx context.Context, on bool) error {
	n.mu.Lock()
	was := n.on
	var err error
	if on {
		err = n.listenLocked() // first: without the servers the rule is of no use
		n.failed = nil
	}
	n.mu.Unlock()
	if err != nil {
		return errors.New("tct cannot listen for the names: " + err.Error())
	}
	rule, err := n.rule()
	if err != nil {
		return err
	}
	if registered := slices.Equal(rule.Servers, []string{Loopback}); on && !registered || !on && len(rule.Servers) > 0 {
		verb := "uninstall"
		if on {
			verb = "install"
		}
		err := n.admin(ctx, verb)
		if err == nil {
			if rule, err = n.rule(); err == nil && on != slices.Equal(rule.Servers, []string{Loopback}) {
				err = errors.New("the rule of Windows did not change")
			}
		}
		if err != nil {
			if on && !was {
				n.Close()
			}
			if errors.Is(err, ErrRefused) || ctx.Err() != nil {
				return err
			}
			return errors.New("the rule of Windows could not be changed: " + err.Error() + ". To see why, run " + byHand + verb)
		}
	}
	n.mu.Lock()
	n.on, n.checked = on, time.Time{}
	if !on {
		n.closeLocked()
	}
	n.mu.Unlock()
	if n.Save != nil {
		return n.Save(on)
	}
	return nil
}
