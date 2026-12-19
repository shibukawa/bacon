package localnames

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Status is how the settings page shows the names.
type Status struct {
	State  string // on, off, waiting (for the user to answer the system) or error
	Detail string
}

// Names runs the DNS server and the router, and has the rule registered with
// the system that makes it ask them. What differs between systems is in
// nrpt_windows.go, resolver_darwin.go and resolver_linux.go.
type Names struct {
	// List returns the running containers.
	List func() []Service
	// Save keeps the choice for the next bacon serve. It may be nil.
	Save func(on bool) error
	// Admin runs this program as administrator with the arguments "install
	// names" or "uninstall names", which the system asks the user about, and
	// waits for it.
	Admin func(args ...string) error

	// Dir is where the certificate authority for HTTPS is kept.
	Dir string
	// SaveHTTPS keeps the choice about HTTPS. It may be nil.
	SaveHTTPS func(on bool) error

	// For tests; the zero values are those of the system.
	DNSAddr, WebAddr, TLSAddr string
	Rule                      func() (Rule, error)
	Resolves                  func() bool
	Store                     *TrustStore

	mu       sync.Mutex
	on       bool
	dns      *DNS
	web      net.Listener
	failed   error // why the servers do not listen although the names are on
	pending  bool  // the system is asking the user
	resolved bool  // the last answer of Resolves, and when
	checked  time.Time

	https     bool
	ca        *CA
	tls       net.Listener
	tlsFailed error // why HTTPS does not listen although it is on
	asking    bool  // the system is asking the user about the certificate
}

// TrustStore is the certificates that the system trusts for the user.
type TrustStore struct {
	Trusted func(der []byte) (bool, error)
	Trust   func(der []byte) error // waits for the user's answer to the system
	Untrust func(der []byte) error // also
}

var systemStore = &TrustStore{Trusted, Trust, Untrust}

func (n *Names) store() *TrustStore {
	if n.Store != nil {
		return n.Store
	}
	return systemStore
}

// Rule is what the system has for a domain.
type Rule struct {
	Servers []string // the DNS servers of the rule; none without a rule
	// Policy says that Group Policy of Windows has rules too. Windows then
	// ignores the ones that programs add on the machine.
	Policy bool
}

// ours reports whether the rule sends the names to bacon.
func (r Rule) ours() bool { return slices.Equal(r.Servers, []string{ruleServer}) }

// ErrRefused is returned if the user did not let the program run as
// administrator.
var ErrRefused = errors.New(System + " did not get the approval of an administrator")

// ErrDeclined is returned if the user answered the system's question about
// the certificate with no.
var ErrDeclined = errors.New(System + " did not change the trusted certificates: its question was answered with no, or this computer does not allow it")

// byHand tells how to do the change in a terminal.
func byHand(verb string) string { return adminTerminal + verb + " names" }

// loopbackOnly lets only this machine connect. macOS lets programs that are
// not administrators listen on port 80 only on all addresses.
type loopbackOnly struct{ net.Listener }

func (l loopbackOnly) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if a, ok := c.RemoteAddr().(*net.TCPAddr); ok && a.IP.IsLoopback() {
			return c, nil
		}
		c.Close()
	}
}

// listen listens on addr for this machine alone.
func listen(addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, inUse(err, "tcp", addr)
	}
	return loopbackOnly{ln}, nil
}

// listenOr listens on fallback if this user may not listen on addr and there
// is a fallback.
func listenOr(addr, fallback string) (net.Listener, error) {
	ln, err := listen(addr)
	if fallback != "" && errors.Is(err, os.ErrPermission) {
		return listen(fallback)
	}
	return ln, err
}

// portOf is the part of a URL for the port of a listener, "" for usual.
func portOf(ln net.Listener, usual int) string {
	if ln == nil {
		return ""
	}
	if a, ok := ln.Addr().(*net.TCPAddr); ok && a.Port != usual {
		return ":" + strconv.Itoa(a.Port)
	}
	return ""
}

// inUse adds to the error of listening on addr which programs have its port.
func inUse(err error, network, addr string) error {
	users := portUsers(network, addr)
	if len(users) == 0 {
		return err
	}
	return fmt.Errorf("%s port %s is used by %s: %w", strings.ToUpper(network), addr, strings.Join(users, ", "), err)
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
	dnsAddr, webAddr, fallback := n.DNSAddr, n.WebAddr, ""
	if dnsAddr == "" {
		dnsAddr, webAddr, fallback = dnsListen, webListen, webFallback
	}
	dns, err := ServeDNS(dnsAddr, netip.MustParseAddr(Loopback))
	if err != nil {
		return inUse(err, "udp", dnsAddr)
	}
	web, err := listenOr(webAddr, fallback)
	if err != nil {
		dns.Close()
		return err
	}
	n.dns, n.web = dns, web
	go (&http.Server{Handler: &Router{List: n.List, CRL: n.crl}, ReadHeaderTimeout: 10 * time.Second}).Serve(web)
	if n.https {
		n.tlsFailed = n.listenTLSLocked()
	}
	return nil
}

// listenTLSLocked starts HTTPS if the names are on and there is an authority.
func (n *Names) listenTLSLocked() error {
	if n.tls != nil || n.dns == nil || n.ca == nil {
		return nil
	}
	addr, fallback := n.TLSAddr, ""
	if addr == "" {
		addr, fallback = tlsListen, tlsFallback
	}
	ln, err := listenOr(addr, fallback)
	if err != nil {
		return err
	}
	ln = tls.NewListener(ln, &tls.Config{GetCertificate: n.ca.Certificate, MinVersion: tls.VersionTLS12})
	n.tls = ln
	// Clients that do not trust the authority end the connection; that is
	// theirs to report, not for the terminal of bacon serve.
	quiet := log.New(io.Discard, "", 0)
	go (&http.Server{Handler: &Router{List: n.List, CRL: n.crl}, ReadHeaderTimeout: 10 * time.Second, ErrorLog: quiet}).Serve(ln)
	return nil
}

// crl is the list of revoked certificates for the router: nil while HTTPS is
// off.
func (n *Names) crl() ([]byte, error) {
	n.mu.Lock()
	ca := n.ca
	n.mu.Unlock()
	if ca == nil {
		return nil, nil
	}
	return ca.CRL()
}

func (n *Names) closeTLSLocked() {
	if n.tls != nil {
		n.tls.Close()
		n.tls = nil
	}
}

func (n *Names) closeLocked() {
	n.closeTLSLocked()
	if n.dns != nil {
		n.dns.Close()
		n.web.Close()
		n.dns, n.web = nil, nil
	}
}

// Start is for the beginning of bacon serve if the names were on when the last
// one ended. Problems show in Status.
func (n *Names) Start() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.on = true
	n.failed = n.listenLocked()
}

// StartHTTPS is for the beginning of bacon serve, after Start, if HTTPS was on
// when the last one ended.
func (n *Names) StartHTTPS() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.https = true
	if n.ca, n.tlsFailed = OpenCA(n.Dir, false); n.tlsFailed == nil {
		n.tlsFailed = n.listenTLSLocked()
	}
}

// Close ends the servers. The rule stays, for the next bacon serve.
func (n *Names) Close() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.closeLocked()
}

func (n *Names) Status() Status {
	n.mu.Lock()
	on, pending, failed, port := n.on, n.pending, n.failed, portOf(n.web, 80)
	n.mu.Unlock()
	if pending {
		return Status{"waiting", askingAdmin}
	}
	rule, err := n.rule()
	switch {
	case !on && len(rule.Servers) > 0:
		return Status{"off", System + " still has the rule for ." + Domain + ". Remove it by turning this on and off, or " + byHand("uninstall")}
	case !on:
		return Status{"off", ""}
	case failed != nil:
		return Status{"error", "bacon cannot listen for the names: " + failed.Error()}
	case err != nil:
		return Status{"error", "The rules of " + System + " cannot be read: " + err.Error()}
	case len(rule.Servers) == 0:
		return Status{"error", System + " has no rule for ." + Domain + ". Turn this on again, or " + byHand("install")}
	case !rule.ours():
		return Status{"error", "The rule of " + System + " sends ." + Domain + " to " + strings.Join(rule.Servers, ", ") + " and not to " + ruleServer + ". Turn this on again."}
	case !n.resolves():
		d := System + " has the rule, but does not find the names."
		if rule.Policy {
			d += " This PC gets rules from Group Policy, and Windows then ignores rules like this one."
		}
		return Status{"error", d}
	}
	d := "http://NAME." + Domain + port + "/ opens the published port of the running container NAME." + listNote
	if port != "" {
		d += portHint
	}
	return Status{"on", d}
}

// admin runs the program as administrator. If ctx ends first it returns, and
// what the user answers later still happens.
func (n *Names) admin(ctx context.Context, verb string) error {
	n.mu.Lock()
	if n.pending {
		n.mu.Unlock()
		return errors.New(System + " still waits for the answer to its question")
	}
	n.pending = true
	n.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		err := n.Admin(verb, "names")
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

// Set turns the names on or off. If the rule of the system has to change it
// waits for the user to answer the system's question.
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
		return errors.New("bacon cannot listen for the names: " + err.Error())
	}
	rule, err := n.rule()
	if err != nil {
		return err
	}
	if registered := rule.ours(); on && !registered || !on && len(rule.Servers) > 0 {
		verb := "uninstall"
		if on {
			verb = "install"
		}
		err := n.admin(ctx, verb)
		if err == nil {
			if rule, err = n.rule(); err == nil && on != rule.ours() {
				err = errors.New("the rule of " + System + " did not change")
			}
		}
		if err != nil {
			if on && !was {
				n.Close()
			}
			if errors.Is(err, ErrRefused) || ctx.Err() != nil {
				return err
			}
			return errors.New("the rule of " + System + " could not be changed: " + err.Error() + ". To see why, run it " + byHand(verb))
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

// HTTPSStatus is how the settings page shows HTTPS for the names.
func (n *Names) HTTPSStatus() Status {
	n.mu.Lock()
	on, names, asking, failed, ca := n.https, n.on, n.asking, n.tlsFailed, n.ca
	port := portOf(n.tls, 443)
	n.mu.Unlock()
	if asking {
		return Status{"waiting", askingTrust}
	}
	if !on {
		if left, _ := OpenCA(n.Dir, false); left != nil {
			if ok, _ := n.store().Trusted(left.DER); ok {
				return Status{"off", System + " still trusts the certificate authority of bacon. Turn this on and off to end that."}
			}
		}
		return Status{"off", ""}
	}
	switch {
	case failed != nil:
		return Status{"error", "bacon cannot serve HTTPS: " + failed.Error()}
	case ca == nil:
		return Status{"error", "The certificate authority of bacon is gone. Turn this on again."}
	case !names:
		return Status{"error", "The names are off, and HTTPS is for the names. Turn them on."}
	}
	if ok, err := n.store().Trusted(ca.DER); err != nil {
		return Status{"error", "The certificates that " + System + " trusts cannot be read: " + err.Error()}
	} else if !ok {
		return Status{"error", System + " does not trust the certificate authority of bacon. Turn this on again."}
	}
	return Status{"on", "https://NAME." + Domain + port + "/ works in programs that use the certificates of " + System + ". Others, like Node.js, need the authority as a file: " + ca.File}
}

// ask runs f, which waits for the user's answer to a question of the system
// about the certificate. If ctx ends first it returns, and what the user
// answers later still happens.
func (n *Names) ask(ctx context.Context, f func() error) error {
	n.mu.Lock()
	if n.asking {
		n.mu.Unlock()
		return errors.New(System + " still waits for the answer to its question")
	}
	n.asking = true
	n.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		err := f()
		n.mu.Lock()
		n.asking = false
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

// SetHTTPS turns HTTPS for the names on or off. Turning it on makes a
// certificate authority and lets the system trust it; turning it off ends
// the trust and deletes the authority with its key. The system asks the user
// both times.
func (n *Names) SetHTTPS(ctx context.Context, on bool) error {
	n.mu.Lock()
	names := n.on
	n.mu.Unlock()
	if on && !names {
		return errors.New("turn the names on first: HTTPS is for the names")
	}
	ca, err := OpenCA(n.Dir, on)
	if err != nil {
		return err
	}
	if ca != nil {
		trusted, err := n.store().Trusted(ca.DER)
		if err != nil {
			return err
		}
		if on && !trusted {
			err = n.ask(ctx, func() error { return n.store().Trust(ca.DER) })
		} else if !on && trusted {
			err = n.ask(ctx, func() error { return n.store().Untrust(ca.DER) })
		}
		if err != nil {
			return err
		}
	}
	n.mu.Lock()
	n.https = on
	if on {
		n.ca = ca
		n.tlsFailed = n.listenTLSLocked()
		err = n.tlsFailed
	} else {
		n.closeTLSLocked()
		n.ca, n.tlsFailed = nil, nil
		// Nothing trusts it any more, and nothing shall be signed with it.
		err = RemoveCA(n.Dir)
	}
	n.mu.Unlock()
	if n.SaveHTTPS != nil {
		if e := n.SaveHTTPS(on); err == nil {
			err = e
		}
	}
	if err != nil && on {
		return errors.New("bacon cannot serve HTTPS: " + err.Error())
	}
	return err
}
