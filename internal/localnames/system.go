//go:build windows || darwin

package localnames

// system is what differs between the systems for Names: where the servers
// listen, the rule that the system has, and how the settings page words it.
type system struct {
	name                      string // Windows, macOS
	dnsAddr, webAddr, tlsAddr string
	server                    string // what Rule.Servers has when the rule is ours
	rule                      string // "the rule of Windows"
	ruleLeft                  string // the rule is there although the names are off
	ruleUnread                string // followed by the error
	noRule                    string
	ruleSends                 string // followed by " .bacon.local to …"
	notFound                  string // the rule is there, and yet the names are not found
	adminWait                 string // while the system asks for an administrator
	certWait                  string // while the system asks about the certificate
	others                    string // programs that do not use the system's certificates
	byHand                    func(verb string) string
}
