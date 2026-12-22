package build

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/validate"
)

func resolver(ips ...string) validate.Resolver {
	return func(context.Context, string) ([]netip.Addr, error) {
		var out []netip.Addr
		for _, ip := range ips {
			out = append(out, netip.MustParseAddr(ip))
		}
		return out, nil
	}
}

func TestPinArgs(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		url  string
		ips  []string
		want []string
	}{
		{"https://github.com/a/b.git", []string{"140.82.112.3"}, []string{"-c", "http.curloptResolve=github.com:443:140.82.112.3"}},
		{"https://git.example.com:8443/a/b", []string{"2606:50c0:8000::153", "140.82.112.3"}, []string{"-c", "http.curloptResolve=git.example.com:8443:[2606:50c0:8000::153]"}},
	} {
		got, err := pinArgs(ctx, c.url, resolver(c.ips...))
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: got %q, %v; want %q", c.url, got, err, c.want)
		}
	}
	// A rebinding resolver: public answer at validation time, private at pin time.
	for _, ips := range [][]string{{"10.0.0.1"}, {"140.82.112.3", "127.0.0.1"}, {}} {
		if _, err := pinArgs(ctx, "https://github.com/a/b", resolver(ips...)); !errors.Is(err, validate.ErrInvalid) {
			t.Errorf("%v: got %v, want ErrInvalid", ips, err)
		}
	}
}

func TestFetchArgs(t *testing.T) {
	pin := []string{"-c", "http.curloptResolve=h:443:1.2.3.4"}
	got := fetchArgs("https://h/a", "main", pin, false)
	want := []string{"-c", "protocol.ext.allow=never", "-c", "protocol.ssh.allow=never", "-c", "protocol.file.allow=never", "-c", "http.followRedirects=false",
		"-c", "http.curloptResolve=h:443:1.2.3.4", "fetch", "--depth", "1", "--no-tags", "--", "https://h/a", "main"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if got := fetchArgs("/repo", "main", nil, true); !slices.Contains(got, "protocol.file.allow=always") {
		t.Fatalf("local fetch must allow file protocol: %q", got)
	}
}

func TestGitEnvIsMinimal(t *testing.T) {
	t.Setenv("HANREL_SECRET", "x")
	t.Setenv("DOCKER_HOST", "unix:///d.sock")
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	// The runtime's client ignores contexts, so build must too, or build and
	// run could reach different daemons.
	t.Setenv("DOCKER_CONTEXT", "other")
	env := childEnv(true, "/tmp/home")
	if slices.Contains(childEnv(false, ""), "DOCKER_CONTEXT=other") {
		t.Error("DOCKER_CONTEXT passed to docker buildx")
	}
	for _, kv := range env {
		if kv == "HANREL_SECRET=x" {
			t.Fatal("leaked parent env")
		}
	}
	for _, kv := range []string{"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "HOME=/tmp/home"} {
		if !slices.Contains(env, kv) {
			t.Errorf("git env missing %s: %q", kv, env)
		}
	}
	if d := childEnv(false, ""); !slices.Contains(d, "DOCKER_HOST=unix:///d.sock") || !slices.Contains(d, "XDG_RUNTIME_DIR=/run/user/1000") || slices.Contains(d, "GIT_TERMINAL_PROMPT=0") {
		t.Errorf("docker env wrong: %q", d)
	}
}

func TestBuildRejectsBadImageTag(t *testing.T) {
	b := &Builder{AllowLocal: true}
	for _, tag := range []string{"", "--push", "hanrel/x:-y", "evil/x:y", "hanrel/X:y", "hanrel/x:y z", "hanrel/x", "hanrel/x-:y", "hanrel/-x:y", "hanrel/" + strings.Repeat("a", 64) + ":y"} {
		if _, err := b.Build(context.Background(), Request{RepoURL: "/nonexistent", Ref: "main", ImageTag: tag}); !errors.Is(err, validate.ErrInvalid) {
			t.Errorf("%q: got %v, want ErrInvalid", tag, err)
		}
	}
}

// Phase 1 has no deploy keys, so ssh URLs are refused before any resolve or
// subprocess: ssh would offer the hanrel user's own keys to any host.
func TestBuildRejectsSSH(t *testing.T) {
	resolved := false
	b := &Builder{Resolve: func(context.Context, string) ([]netip.Addr, error) {
		resolved = true
		return []netip.Addr{netip.MustParseAddr("140.82.112.3")}, nil
	}}
	for _, u := range []string{"ssh://git@github.com/a/b", "git@github.com:a/b.git"} {
		_, err := b.Build(context.Background(), Request{RepoURL: u, Ref: "main", ImageTag: "hanrel/x:y"})
		if !errors.Is(err, validate.ErrInvalid) || !strings.Contains(err.Error(), "ssh") {
			t.Errorf("%s: got %v, want ErrInvalid naming ssh", u, err)
		}
	}
	if resolved {
		t.Error("ssh URL reached the resolver")
	}
	if _, err := pinArgs(context.Background(), "ssh://git@github.com/a/b", resolver("140.82.112.3")); !errors.Is(err, validate.ErrInvalid) {
		t.Errorf("pinArgs ssh: got %v, want ErrInvalid", err)
	}
}
