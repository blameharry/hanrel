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

func TestPublicAddr(t *testing.T) {
	for _, ip := range []string{"140.82.112.3", "2606:50c0:8000::153"} {
		require(t, PublicAddr(netip.MustParseAddr(ip)) == nil, "%s should pass", ip)
	}
	for _, ip := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "::1", "::ffff:10.0.0.1", "fd00::1"} {
		require(t, errors.Is(PublicAddr(netip.MustParseAddr(ip)), ErrInvalid), "%s should be blocked", ip)
	}
	require(t, errors.Is(PublicAddr(netip.Addr{}), ErrInvalid), "zero addr should be blocked")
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
