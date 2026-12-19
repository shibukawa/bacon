//go:build !windows && !darwin && !linux

package localnames

import "errors"

// Supported says that bacon can register names with this system.
const Supported = false

const (
	System   = "this system"
	Loopback = "127.0.0.1"

	dnsListen                          = "127.0.0.1:15353"
	webListen                          = "127.0.0.1:80"
	tlsListen                          = "127.0.0.1:443"
	ruleServer                         = dnsListen
	webFallback, tlsFallback, portHint = "", "", ""

	adminTerminal = "as administrator: bacon "
	askingAdmin   = "The system asks for an administrator."
	askingTrust   = "The system asks about the certificate."
	RuleNote      = ""
	TrustNote     = ""
	AdminHint     = ""
	listNote      = ""
	crlURL        = ""
)

var errUnsupported = errors.New("names for containers are not available on this system yet")

func ReadRule(string) (Rule, error)      { return Rule{}, errUnsupported }
func Register(bool) error                { return errUnsupported }
func Elevated() bool                     { return false }
func RunAsAdmin(string, ...string) error { return errUnsupported }
func Trusted([]byte) (bool, error)       { return false, errUnsupported }
func Trust([]byte) error                 { return errUnsupported }
func Untrust([]byte) error               { return errUnsupported }
func portUsers(string, string) []string  { return nil }
