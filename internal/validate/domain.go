package validate

import (
	"regexp"
	"strings"
)

var domainNameRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

// maxDomain leaves room for the "_acme-challenge." label in front of the
// host inside DNS's 253 characters.
const maxDomain = 253 - len("_acme-challenge.")

// Domain allows a full lowercase DNS name of at least two labels, with no
// wildcard and no trailing dot. The last label starts with a letter, so no
// IP address passes. IDNs are accepted in their xn-- form.
func Domain(s string) error {
	if len(s) > maxDomain || !domainNameRe.MatchString(s) {
		return invalid("domain", "must be a full DNS name such as www.example.com: lowercase, no wildcard, no port (IDNs in xn-- form)")
	}
	return nil
}

// Under reports whether host is domain or a name below it.
func Under(host, domain string) bool {
	return host == domain || strings.HasSuffix(host, "."+domain)
}
