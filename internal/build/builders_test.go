package build

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/validate"
)

func TestScopeName(t *testing.T) {
	for _, c := range []struct {
		s    Scope
		want string
	}{
		{Scope{ScopeTeam, "tm_ab12"}, "hanrel-bk-tm_ab12"},
		{Scope{ScopePreview, "p_x"}, "hanrel-bkp-p_x"},
		{Scope{ScopeFork, "d_y"}, "hanrel-bkf-d_y"},
		{Scope{ScopeTeam, "default"}, "hanrel-bk-default"},
	} {
		got, err := c.s.Name()
		if err != nil || got != c.want {
			t.Errorf("%+v.Name() = %q, %v; want %q", c.s, got, err, c.want)
		}
	}
	for _, s := range []Scope{
		{ScopeTeam, "a-b"}, {ScopeTeam, "a/b"}, {ScopeTeam, "../x"}, {ScopeTeam, "Tm_a"}, {ScopeTeam, ""},
		{ScopeTeam, strings.Repeat("a", 41)}, {"", "tm_a"}, {"other", "tm_a"},
	} {
		if got, err := s.Name(); err == nil {
			t.Errorf("%+v.Name() = %q, want an error", s, got)
		}
	}
	if _, err := (Scope{ScopeTeam, strings.Repeat("a", 40)}).Name(); err != nil {
		t.Errorf("40 char ID: %v", err)
	}
}

func TestBuildxArgsBuilder(t *testing.T) {
	got := buildxArgs("hanrel-bk-tm_a", "hanrel/app:d1", "/w/Dockerfile", "/src", map[string]string{"A": "/w/A"}, "--target", "x")
	want := []string{"buildx", "build", "--builder", "hanrel-bk-tm_a", "--provenance=false", "--load"}
	if !slices.Equal(got[:len(want)], want) {
		t.Fatalf("argv starts %q, want %q", got, want)
	}
	for _, a := range got {
		for _, bad := range []string{"--allow", "--network"} {
			if strings.HasPrefix(a, bad) {
				t.Errorf("argv has %s: %q", bad, got)
			}
		}
	}
}

func TestBuildkitdToml(t *testing.T) {
	b := &Builders{ConfDir: filepath.Join(t.TempDir(), "buildkit")}
	if err := b.WriteConfig(false); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(b.ConfDir, "buildkitd.toml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, want := range []string{"insecure-entitlements = []", `maxUsedSpace = "5GB"`, "max-parallelism = 2", "maxAge = 86400", "maxEntries = 50"} {
		if !strings.Contains(s, want) {
			t.Errorf("buildkitd.toml lacks %q:\n%s", want, s)
		}
	}
	for _, bad := range []string{"security.insecure", "network.host"} {
		if strings.Contains(s, bad) {
			t.Errorf("buildkitd.toml has %q:\n%s", bad, s)
		}
	}
	m := regexp.MustCompile(`(?m)^\s*allowedRepositories = \[(.*)\]$`).FindStringSubmatch(s)
	if m == nil {
		t.Fatalf("no allowedRepositories line:\n%s", s)
	}
	var got []string
	for q := range strings.SplitSeq(m[1], ", ") {
		u, err := strconv.Unquote(q)
		if err != nil {
			t.Fatalf("allowedRepositories entry %q: %v", q, err)
		}
		got = append(got, u)
	}
	if !slices.Equal(got, frontendAllow) {
		t.Errorf("allowedRepositories = %q, want %q", got, frontendAllow)
	}
	// Not rootless (Docker Desktop, --allow-rootful CI): the container's
	// user namespace is the daemon's whole range.
	for _, f := range []string{"subuid", "subgid"} {
		raw, err := os.ReadFile(filepath.Join(b.ConfDir, f)) //nolint:gosec // G304: test temp dir
		if err != nil || string(raw) != "user:1:999\nuser:1001:64536\n" {
			t.Errorf("%s = %q, %v", f, raw, err)
		}
	}
	if fi, err := os.Stat(b.ConfDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("ConfDir mode: %v %v", fi, err)
	}
}

func TestSubIDCount(t *testing.T) {
	write := func(s string) string {
		p := filepath.Join(t.TempDir(), "subid")
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, c := range []struct {
		file string
		want int // 0: error
	}{
		{"ubuntu:100000:65536\nhanrel:231072:65536\n", 65536},
		{"1001:231072:100000\n", 100000},                  // by uid
		{"hanrel:231072:65535\n", 0},                      // too small for uid 65534
		{"hanrel:231072:65536\nhanrel:400000:65536\n", 0}, // two ranges
		{"hanrel:231072:65536\n1001:400000:65536\n", 0},   // two ranges, name and uid
		{"ubuntu:100000:65536\n", 0},                      // none
		{"hanrel:x:65536\n", 0},
	} {
		got, err := subIDCount(write(c.file), "hanrel", "1001")
		if c.want == 0 && err == nil {
			t.Errorf("%q: got %d, want an error", c.file, got)
		}
		if c.want != 0 && (err != nil || got != c.want) {
			t.Errorf("%q: got %d, %v; want %d", c.file, got, err, c.want)
		}
	}
}

func TestFetchRefNeedsWantCommit(t *testing.T) {
	b := &Builder{AllowLocal: true}
	_, err := b.Build(t.Context(), Request{RepoURL: t.TempDir(), Ref: "main", FetchRef: "refs/pull/3/head", ImageTag: "hanrel/web:d_1", CacheKey: "k"})
	if !errors.Is(err, validate.ErrInvalid) || !strings.Contains(err.Error(), "expected commit") {
		t.Fatalf("got %v", err)
	}
}
