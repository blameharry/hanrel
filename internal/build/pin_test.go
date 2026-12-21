package build

import (
	"context"
	"errors"
	"net/netip"
	"slices"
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
		{"git@github.com:a/b.git", []string{"140.82.112.3"}, nil},
		{"ssh://git@github.com/a/b", []string{"140.82.112.3"}, nil},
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
	want := []string{"-c", "protocol.ext.allow=never", "-c", "protocol.file.allow=never", "-c", "http.followRedirects=false",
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
	env := childEnv(true, "/tmp/home")
	for _, kv := range env {
		if kv == "HANREL_SECRET=x" {
			t.Fatal("leaked parent env")
		}
	}
	for _, kv := range []string{"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "HOME=/tmp/home", "GIT_SSH_COMMAND=ssh -o BatchMode=yes"} {
		if !slices.Contains(env, kv) {
			t.Errorf("git env missing %s: %q", kv, env)
		}
	}
	if d := childEnv(false, ""); !slices.Contains(d, "DOCKER_HOST=unix:///d.sock") || slices.Contains(d, "GIT_TERMINAL_PROMPT=0") {
		t.Errorf("docker env wrong: %q", d)
	}
}

func TestBuildRejectsBadImageTag(t *testing.T) {
	b := &Builder{AllowLocal: true}
	for _, tag := range []string{"", "--push", "hanrel/x:-y", "evil/x:y", "hanrel/X:y", "hanrel/x:y z", "hanrel/x"} {
		if _, err := b.Build(context.Background(), Request{RepoURL: "/nonexistent", Ref: "main", ImageTag: tag}); !errors.Is(err, validate.ErrInvalid) {
			t.Errorf("%q: got %v, want ErrInvalid", tag, err)
		}
	}
}
