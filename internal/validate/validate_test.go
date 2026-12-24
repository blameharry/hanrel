package validate

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func require(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}

func fixed(ip string) Resolver {
	return func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr(ip)}, nil
	}
}

func TestValidateGitURL(t *testing.T) {
	ctx := context.Background()
	public := fixed("140.82.112.3")
	for _, u := range []string{"https://github.com/a/b.git", "git@github.com:a/b.git", "ssh://git@github.com/a/b"} {
		require(t, GitURL(ctx, u, public) == nil, "%q should pass: %v", u, GitURL(ctx, u, public))
	}
	for _, u := range []string{"ext::sh -c id", "file:///etc", "http://github.com/a/b", "https://user:pw@github.com/a/b", "https://ghp_token@github.com/a/b", "--upload-pack=x"} {
		err := GitURL(ctx, u, public)
		require(t, errors.Is(err, ErrInvalid), "%q should fail with ErrInvalid, got %v", u, err)
	}
	for _, ip := range []string{"127.0.0.1", "10.0.0.5", "192.168.1.1", "169.254.169.254", "100.64.0.1", "::1", "fd00:ec2::254",
		"::7f00:1", "2002:7f00:1::1", "2001:0:4136:e378::1", "fec0::1", "192.0.0.8", "198.18.0.1"} {
		err := GitURL(ctx, "https://evil.test/x", fixed(ip))
		require(t, errors.Is(err, ErrInvalid), "host resolving to %s should fail, got %v", ip, err)
	}
	for _, u := range []string{"https://127.1/x", "https://0x7f.1/x", "https://2130706433/x", "git@127.1:a/b", "ssh://git@0X7F000001/a", "https://evil.017/x"} {
		err := GitURL(ctx, u, public)
		require(t, errors.Is(err, ErrInvalid), "numeric host %q must be rejected before resolving, got %v", u, err)
	}
	err := GitURL(ctx, "https://user:pw@github.com/a/b", public)
	require(t, err != nil && !strings.Contains(err.Error(), "pw"), "error must not echo secrets: %v", err)
}

func TestValidateRef(t *testing.T) {
	for _, r := range []string{"main", "feature/x", "v1.2.3", "0123456789abcdef0123456789abcdef01234567"} {
		require(t, Ref(r) == nil, "%q should pass: %v", r, Ref(r))
	}
	for _, r := range []string{"-x", "--upload-pack=y", "a..b", "a@{1}", "x.lock", "a/", ""} {
		require(t, errors.Is(Ref(r), ErrInvalid), "%q should fail", r)
	}
}

func TestValidateNamesAndKeys(t *testing.T) {
	for _, n := range []string{"web", "a-1", "a", "a--b", "a-b--c", strings.Repeat("a", 63)} {
		require(t, ProjectName(n) == nil, "%q should be a valid name", n)
	}
	for _, n := range []string{"Web", "-a", "a_b", "a-", "web-", "api", strings.Repeat("a", 64), ""} {
		require(t, errors.Is(ProjectName(n), ErrInvalid), "%q should be invalid", n)
	}
	require(t, EnvKey("DATABASE_URL") == nil, "DATABASE_URL should be valid")
	for _, k := range []string{"1X", "A-B"} {
		require(t, errors.Is(EnvKey(k), ErrInvalid), "%q should be invalid", k)
	}
}

func TestProjectNameReserved(t *testing.T) {
	for _, n := range []string{"foo-git-bar", "a-dpl-b", "xn--abc", "ab--c", "foo-git", "foo-dpl"} {
		require(t, errors.Is(ProjectName(n), ErrInvalid), "%q should be reserved", n)
	}
	for _, n := range []string{"git", "dpl", "foo-gitx", "a-b-c", "git-foo", "dpl-foo"} {
		require(t, ProjectName(n) == nil, "%q should be accepted, got %v", n, ProjectName(n))
	}
}

// Every range of the IANA special-purpose registries that is not globally
// reachable, and others that lead to one: the first and the last address.
func TestPublicAddr(t *testing.T) {
	last := func(p netip.Prefix) netip.Addr {
		b := p.Addr().AsSlice()
		for i := p.Bits(); i < len(b)*8; i++ {
			b[i/8] |= 0x80 >> (i % 8)
		}
		a, _ := netip.AddrFromSlice(b)
		return a
	}
	for _, r := range []string{
		// IPv4 registry
		"0.0.0.0/8", "0.0.0.0/32", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.0.0/29", "192.0.0.8/32", "192.0.0.170/32", "192.0.0.171/32", "192.0.2.0/24",
		"192.88.99.0/24", "192.88.99.2/32", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"240.0.0.0/4", "255.255.255.255/32",
		// IPv4, not in it: multicast, and the metadata services of clouds
		"224.0.0.0/4", "169.254.169.254/32", "168.63.129.16/32", "100.100.100.200/32", "192.0.0.192/32",
		// IPv6 registry
		"::1/128", "::/128", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "100:0:0:1::/64", "2001::/23", "2001::/32",
		"2001:2::/48", "2001:10::/28", "2001:db8::/32", "2002::/16", "3fff::/20", "5f00::/16", "fc00::/7", "fe80::/10",
		// IPv6, not in it: compatible, translated, NSAP, site local, multicast, metadata, never handed out
		"::/96", "::ffff:0:0:0/96", "200::/7", "fec0::/10", "ff00::/8", "fd00:ec2::254/128", "4000::/3", "e000::/4",
	} {
		p := netip.MustParsePrefix(r)
		for _, a := range []netip.Addr{p.Addr(), last(p)} {
			if err := PublicAddr(a); !errors.Is(err, ErrInvalid) {
				t.Errorf("%s in %s passed", a, r)
			}
			if a.Is4() { // the same address, written as IPv6
				if err := PublicAddr(netip.AddrFrom16(a.As16())); !errors.Is(err, ErrInvalid) {
					t.Errorf("::ffff:%s in %s passed", a, r)
				}
			}
		}
	}
	for _, ip := range []string{"64:ff9b::a9fe:a9fe", "64:ff9b:1::7f00:1", "::ffff:0:127.0.0.1", "::127.0.0.1", "2002:a00:1::", "2606:50c0:8000::153%eth0", "::ffff:10.0.0.1%eth0"} {
		if err := PublicAddr(netip.MustParseAddr(ip)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s passed", ip)
		}
	}
	if err := PublicAddr(netip.Addr{}); !errors.Is(err, ErrInvalid) {
		t.Error("the zero address passed")
	}

	for _, ip := range []string{
		"140.82.112.3", "2606:50c0:8000::153", "::ffff:140.82.112.3",
		// right before and after the ranges
		"1.0.0.0", "9.255.255.255", "11.0.0.0", "100.63.255.255", "100.128.0.0", "126.255.255.255", "128.0.0.0",
		"168.63.129.15", "168.63.129.17", "169.253.255.255", "169.255.0.0", "172.15.255.255", "172.32.0.0",
		"191.255.255.255", "192.0.1.0", "192.0.1.255", "192.0.3.0", "192.88.98.255", "192.88.100.0", "192.167.255.255",
		"192.169.0.0", "198.17.255.255", "198.20.0.0", "198.51.99.255", "198.51.101.0", "203.0.112.255", "203.0.114.0", "223.255.255.255",
		"2000::", "2000:ffff:ffff:ffff:ffff:ffff:ffff:ffff", "2001:200::", "2001:db7:ffff:ffff:ffff:ffff:ffff:ffff", "2001:db9::",
		"2001:ffff:ffff:ffff:ffff:ffff:ffff:ffff", "2003::", "3ffe:ffff:ffff:ffff:ffff:ffff:ffff:ffff", "3fff:1000::",
		// special, but globally reachable by the registry
		"192.31.196.1", "192.52.193.1", "192.175.48.1", "2620:4f:8000::1",
	} {
		if err := PublicAddr(netip.MustParseAddr(ip)); err != nil {
			t.Errorf("%s is refused", ip)
		}
	}
}

func TestPaths(t *testing.T) {
	for p, ok := range map[string]bool{"/data": true, "/var/lib/app": true, "/": false, "": false, "data": false, "/a/../b": false, "/a/": false, "/proc": false, "/proc/1": false, "/sys/x": false, "/dev": false, "/process": true, "/a:rw": false, "/a b": false} {
		if err := MountPath(p); (err == nil) != ok {
			t.Errorf("MountPath(%q) = %v", p, err)
		}
	}
	for p, ok := range map[string]bool{"apps/api": true, "Dockerfile.prod": true, "@scope/x": true, "": false, ".": false, "..": false, "../x": false, "a/../../x": false, "/etc": false, "a//b": false, "a/": false, "-f": false, "a/./b": false, "a b": false, "..x": true} {
		if err := RepoPath(p); (err == nil) != ok {
			t.Errorf("RepoPath(%q) = %v", p, err)
		}
	}
}
