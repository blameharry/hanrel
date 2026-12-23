// Package validate holds the allowlists every external input passes through
// before hanrel uses it. Errors wrap ErrInvalid and name the field, never the value.
package validate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"strings"
)

// ErrInvalid is wrapped by every validation error.
var ErrInvalid = errors.New("invalid input")

// Resolver looks up a host. Production code passes SystemResolver.
type Resolver func(ctx context.Context, host string) ([]netip.Addr, error)

// SystemResolver resolves host with net.DefaultResolver.
func SystemResolver(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

var (
	projectNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	mountPathRe   = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)
	repoPathRe    = regexp.MustCompile(`^[A-Za-z0-9._@][A-Za-z0-9._@/-]*$`)
	envKeyRe      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,255}$`)
	refRe         = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,255}$`)
	hostRe        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)
	userRe        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	pathRe        = regexp.MustCompile(`^[A-Za-z0-9._~/-]+$`)
	scpRe         = regexp.MustCompile(`^git@([^:/]+):(.+)$`)
)

func invalid(field, why string) error { return fmt.Errorf("%w: %s: %s", ErrInvalid, field, why) }

// ProjectName allows a DNS label, ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$, since
// it becomes <name>.<base domain>. "api" is reserved for the API host.
// Preview hosts are <name>-git-<branch> and <name>-dpl-<id>, so a name must
// not contain "-git-" or "-dpl-", nor end in "-git" or "-dpl" (else "web-git"
// plus branch "x" and "web" plus branch "git-x" share a host). Characters 3
// and 4 must not be "--": that covers "xn--" punycode, and Let's Encrypt
// refuses the other reserved LDH labels too.
func ProjectName(s string) error {
	if !projectNameRe.MatchString(s) {
		return invalid("project name", "must be a DNS label: 1 to 63 of [a-z0-9-], not starting or ending with '-'")
	}
	if s == "api" {
		return invalid("project name", "\"api\" is reserved")
	}
	if len(s) >= 4 && s[2:4] == "--" {
		return invalid("project name", "characters 3 and 4 must not be \"--\" (reserved for IDN labels like xn--)")
	}
	for _, infix := range []string{"-git-", "-dpl-"} {
		if strings.Contains(s+"-", infix) {
			return invalid("project name", "must not contain \""+infix+"\" or end in \""+infix[:4]+"\" (reserved for preview URLs)")
		}
	}
	return nil
}

// ServiceName allows a DNS label: the service's name on the project network.
// "localhost" would shadow every container's own loopback name.
func ServiceName(s string) error {
	if !projectNameRe.MatchString(s) || s == "localhost" {
		return invalid("service name", "must be a DNS label: 1 to 63 of [a-z0-9-], not starting or ending with '-', and not \"localhost\"")
	}
	return nil
}

// MountPath allows an absolute, clean container path of [A-Za-z0-9._/-] that
// is not the root and hides none of the kernel's own file systems.
func MountPath(s string) error {
	if len(s) > 255 || !mountPathRe.MatchString(s) || path.Clean(s) != s {
		return invalid("mount path", "must be an absolute, clean path of [A-Za-z0-9._/-], not /")
	}
	for _, sys := range []string{"/proc", "/sys", "/dev"} {
		if s == sys || strings.HasPrefix(s, sys+"/") {
			return invalid("mount path", "must not be under "+sys)
		}
	}
	return nil
}

// RepoPath allows a relative path of [A-Za-z0-9._@/-] inside a repo, with no
// "." or ".." part and no leading '-'.
func RepoPath(s string) error {
	if len(s) > 255 || !repoPathRe.MatchString(s) || path.Clean(s) != s || s == "." || s == ".." || strings.HasPrefix(s, "../") {
		return invalid("path", "must be a relative path inside the repo, of [A-Za-z0-9._@/-]")
	}
	return nil
}

// EnvKey allows ^[A-Za-z_][A-Za-z0-9_]{0,255}$.
func EnvKey(s string) error {
	if !envKeyRe.MatchString(s) {
		return invalid("env key", "must match [A-Za-z_][A-Za-z0-9_]{0,255}")
	}
	return nil
}

// Ref allows 1..255 chars of [A-Za-z0-9._/-], with no leading '-', no "..",
// no "@{", and no trailing ".lock" or "/".
func Ref(s string) error {
	switch {
	case !refRe.MatchString(s):
		return invalid("ref", "must be 1 to 255 chars of [A-Za-z0-9._/-]")
	case strings.HasPrefix(s, "-"):
		return invalid("ref", "must not start with '-'")
	case strings.Contains(s, ".."), strings.Contains(s, "@{"):
		return invalid("ref", "must not contain '..' or '@{'")
	case strings.HasSuffix(s, ".lock"), strings.HasSuffix(s, "/"):
		return invalid("ref", "must not end in '.lock' or '/'")
	}
	return nil
}

// GitURL allows https://host/path, ssh://user@host/path and git@host:path.
// Every other scheme, any userinfo on https, any password in userinfo, and any host that resolves to
// a non-public address are rejected.
func GitURL(ctx context.Context, raw string, resolve Resolver) error {
	if raw == "" || strings.HasPrefix(raw, "-") || strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return invalid("git url", "empty, leading '-', or contains whitespace or control characters")
	}
	var host, path string
	if m := scpRe.FindStringSubmatch(raw); m != nil && !strings.Contains(raw, "://") {
		host, path = m[1], m[2]
	} else {
		u, err := url.Parse(raw)
		if err != nil {
			return invalid("git url", "unparseable")
		}
		if u.Scheme != "https" && u.Scheme != "ssh" {
			return invalid("git url", "scheme must be https or ssh")
		}
		if u.Scheme == "https" && u.User != nil {
			// A user part on https is usually a token: no credentials in Phase 1.
			return invalid("git url", "https url must not contain userinfo (credentials are not supported)")
		}
		if u.User != nil {
			if _, hasPw := u.User.Password(); hasPw {
				return invalid("git url", "must not contain a password")
			}
			if !userRe.MatchString(u.User.Username()) {
				return invalid("git url", "bad user")
			}
		}
		if u.Scheme == "ssh" && u.User == nil {
			return invalid("git url", "ssh url needs a user")
		}
		if u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
			return invalid("git url", "must not have a query or fragment")
		}
		if p := u.Port(); p != "" && strings.TrimLeft(p, "0123456789") != "" {
			return invalid("git url", "bad port")
		}
		host, path = u.Hostname(), strings.TrimPrefix(u.Path, "/")
	}
	if path == "" || strings.HasPrefix(path, "-") || !pathRe.MatchString(path) || strings.Contains(path, "..") {
		return invalid("git url", "bad path")
	}

	var addrs []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{ip}
	} else if !hostRe.MatchString(host) || numericHost(host) {
		return invalid("git url", "bad host")
	} else if addrs, err = resolve(ctx, host); err != nil || len(addrs) == 0 {
		return invalid("git url", "host does not resolve")
	}
	for _, a := range addrs {
		if blocked(a) {
			return invalid("git url", "host resolves to a non-public address")
		}
	}
	return nil
}

// PublicAddr rejects any address GitURL would block (loopback, private,
// link-local, metadata and the other non-public ranges below).
func PublicAddr(a netip.Addr) error {
	if blocked(a) {
		return invalid("address", "non-public address")
	}
	return nil
}

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),     // "this network", routes to localhost on Linux
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT
	netip.MustParsePrefix("240.0.0.0/4"),   // reserved and broadcast
	netip.MustParsePrefix("192.0.0.0/24"),  // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"), // benchmarking
	netip.MustParsePrefix("::/96"),         // IPv4-compatible ::a.b.c.d
	netip.MustParsePrefix("2002::/16"),     // 6to4, embeds an IPv4 address
	netip.MustParsePrefix("2001::/32"),     // Teredo, embeds an IPv4 address
	netip.MustParsePrefix("fec0::/10"),     // deprecated site-local
	netip.MustParsePrefix("64:ff9b::/96"),  // NAT64, can embed any IPv4 address
	netip.MustParsePrefix("fd00:ec2::254/128"),
	netip.MustParsePrefix("169.254.169.254/32"),
}

// ponytail: covers loopback, RFC1918/ULA, link-local, CGNAT, IPv4-embedding IPv6
// ranges, multicast, reserved and metadata; documentation ranges are not blocked.
func blocked(a netip.Addr) bool {
	a = a.Unmap()
	if a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() ||
		a.IsInterfaceLocalMulticast() || a.IsMulticast() || a.IsUnspecified() || !a.IsValid() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// numericHost reports hosts whose last label is all digits or hex (127.1,
// 0x7f.1, 2130706433). Some resolvers read these as IPv4 addresses.
func numericHost(host string) bool {
	host = strings.TrimSuffix(host, ".")
	last := strings.ToLower(host[strings.LastIndexByte(host, '.')+1:])
	return strings.HasPrefix(last, "0x") || strings.TrimLeft(last, "0123456789") == ""
}
