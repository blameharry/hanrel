package build

import (
	"context"
	"encoding/base64"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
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
		"-c", "credential.helper=", "-c", "http.curloptResolve=h:443:1.2.3.4", "fetch", "--depth", "1", "--no-tags", "--", "https://h/a", "main"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if got := fetchArgs("/repo", "main", nil, true); !slices.Contains(got, "protocol.file.allow=always") {
		t.Fatalf("local fetch must allow file protocol: %q", got)
	}
}

func TestGitAuthEnv(t *testing.T) {
	got := gitAuthEnv("https://github.com/a/b", "ghs_x")
	want := []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.https://github.com/.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:ghs_x"))}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if got := gitAuthEnv("https://127.0.0.1:8443/a/b.git", "t"); got[1] != "GIT_CONFIG_KEY_0=http.https://127.0.0.1:8443/.extraHeader" {
		t.Fatalf("port dropped from the header's URL: %q", got[1])
	}
}

func TestBuildRejectsBadCommitAndFetchRef(t *testing.T) {
	b := &Builder{AllowLocal: true}
	for _, r := range []Request{
		{RepoURL: "/r", Ref: "main", WantCommit: "abc"},
		{RepoURL: "/r", Ref: "main", WantCommit: strings.Repeat("G", 40)},
		{RepoURL: "/r", Ref: "main", FetchRef: "--upload-pack=x"},
		{RepoURL: "/r", Ref: "main", GitToken: "ghs_x"}, // a token only ever goes to an https host
	} {
		r.ImageTag, r.CacheKey = "hanrel/x:y", "p_1"
		if _, err := b.Build(context.Background(), r); !errors.Is(err, validate.ErrInvalid) {
			t.Errorf("%+v: got %v, want ErrInvalid", r, err)
		}
	}
}

func TestGitEnvIsMinimal(t *testing.T) {
	t.Setenv("HANREL_SECRET", "x")
	t.Setenv("DOCKER_HOST", "unix:///d.sock")
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	// The runtime's client ignores contexts, so build must too, or build and
	// run could reach different daemons.
	t.Setenv("DOCKER_CONTEXT", "other")
	// An inherited askpass (VS Code sets GIT_ASKPASS) would make git prompt or hang.
	t.Setenv("GIT_ASKPASS", "/bin/echo")
	t.Setenv("SSH_ASKPASS", "/bin/echo")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	env := childEnv(true, "/tmp/home")
	// Without one, the CLI takes the active context of ~/.docker, and buildx
	// refuses --builder default while that is another one (Docker Desktop).
	if d := childEnv(false, ""); slices.Contains(d, "DOCKER_CONTEXT=other") || !slices.Contains(d, "DOCKER_CONTEXT=default") {
		t.Errorf("docker buildx does not use the default context: %q", d)
	}
	for _, kv := range env {
		if kv == "HANREL_SECRET=x" || strings.HasPrefix(kv, "GIT_ASKPASS=") || strings.HasPrefix(kv, "SSH_ASKPASS=") || strings.HasPrefix(kv, "GIT_CONFIG_COUNT=") {
			t.Fatalf("leaked parent env %s", kv)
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
		if _, err := b.Build(context.Background(), Request{RepoURL: "/nonexistent", Ref: "main", ImageTag: tag, CacheKey: "p_1"}); !errors.Is(err, validate.ErrInvalid) {
			t.Errorf("%q: got %v, want ErrInvalid", tag, err)
		}
	}
}

// ssh URLs are refused before any resolve or subprocess: ssh would offer the
// hanrel user's own keys to any host.
func TestBuildRejectsSSH(t *testing.T) {
	resolved := false
	b := &Builder{Resolve: func(context.Context, string) ([]netip.Addr, error) {
		resolved = true
		return []netip.Addr{netip.MustParseAddr("140.82.112.3")}, nil
	}}
	for _, u := range []string{"ssh://git@github.com/a/b", "git@github.com:a/b.git"} {
		_, err := b.Build(context.Background(), Request{RepoURL: u, Ref: "main", ImageTag: "hanrel/x:y", CacheKey: "p_1"})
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

func TestBuildxArgs(t *testing.T) {
	got := buildxArgs("default", "hanrel/app:d1", "/w/Dockerfile", "/src", map[string]string{"B": "V1", "A": "V0"})
	want := []string{"buildx", "build", "--builder", "default", "--provenance=false", "--load", "-t", "hanrel/app:d1", "-f", "/w/Dockerfile",
		"--secret", "id=A,env=V0", "--secret", "id=B,env=V1", "/src"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	// Through secretEnv: values stay in the environment, never in argv.
	ids, _, err := secretEnv(map[string]string{"TOKEN": "s3cr3tvalue", "OTHER": "hunter2"})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range buildxArgs("default", "hanrel/app:d1", "/w/Dockerfile", "/src", ids, "--target", "x") {
		if strings.Contains(a, "s3cr3tvalue") || strings.Contains(a, "hunter2") {
			t.Errorf("argv element %q contains a secret value", a)
		}
		for _, bad := range []string{"--allow", "--network", "--build-arg"} {
			if strings.HasPrefix(a, bad) {
				t.Errorf("argv has %s", bad)
			}
		}
	}
}

func TestSecretEnv(t *testing.T) {
	env := map[string]string{"PATH": "/evil", "DOCKER_HOST": "tcp://evil", "EMPTY": "", "MULTI": "a,b\n\"c\""}
	ids, vars, err := secretEnv(env)
	if err != nil || len(ids) != len(env) || len(vars) != len(env) {
		t.Fatalf("ids %v, vars %v, %v", ids, vars, err)
	}
	// Every key maps to its value, and no key names a variable of buildx's.
	for k, v := range env {
		if !slices.Contains(vars, ids[k]+"="+v) || !strings.HasPrefix(ids[k], "HANREL_SECRET_") {
			t.Errorf("%s: %q in %q", k, ids[k], vars)
		}
	}
	if _, _, err := secretEnv(map[string]string{"1BAD": "v"}); !errors.Is(err, validate.ErrInvalid) {
		t.Errorf("1BAD: got %v, want ErrInvalid", err)
	}
	for _, v := range []string{"value\x00rest", strings.Repeat("v", maxEnvVar)} {
		if _, _, err := secretEnv(map[string]string{"OK": "v", "BROKEN": v}); err == nil || !strings.Contains(err.Error(), "BROKEN") || strings.Contains(err.Error(), "value") {
			t.Errorf("%d bytes: %.200v", len(v), err)
		}
	}
	if _, _, err := secretEnv(map[string]string{"BIG": strings.Repeat("v", 120<<10)}); err != nil {
		t.Errorf("120 KiB: %v", err)
	}
}

func TestSweepWorkDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "builds")
	if n, err := SweepWorkDir(dir); n != 0 || err != nil {
		t.Fatalf("no directory yet: %d, %v", n, err)
	}
	left := filepath.Join(dir, "hanrel-build-1", "secrets")
	if err := os.MkdirAll(left, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(left, "API_KEY"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"hanrel-file-2", "hanrel-planner-3", "photos"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := SweepWorkDir(dir); n != 3 || err != nil {
		t.Fatalf("sweep: %d, %v", n, err)
	}
	if e, err := os.ReadDir(dir); err != nil || len(e) != 1 || e[0].Name() != "photos" {
		t.Fatalf("left behind: %v, %v", e, err)
	}
}

func TestBuildRejectsBadCacheKey(t *testing.T) {
	b := &Builder{AllowLocal: true}
	for _, k := range []string{"", "../x", "A", strings.Repeat("a", 65), "a,b", "a b"} {
		_, err := b.Build(context.Background(), Request{RepoURL: "/nonexistent", Ref: "main", ImageTag: "hanrel/x:y", CacheKey: k})
		if !errors.Is(err, validate.ErrInvalid) || !strings.Contains(err.Error(), "cache key") {
			t.Errorf("%q: got %v, want ErrInvalid naming cache key", k, err)
		}
	}
}

// An image tag's project part is validate.ProjectName, so a name that could
// never be a project (trailing '-', "api") is not a valid tag either.
func TestImageTagNoTrailingHyphen(t *testing.T) {
	for _, tag := range []string{"hanrel/app-:x", "hanrel/api:x"} {
		if err := checkImageTag(tag); !errors.Is(err, validate.ErrInvalid) {
			t.Errorf("%q: got %v, want ErrInvalid", tag, err)
		}
	}
	if err := checkImageTag("hanrel/app:d_1"); err != nil {
		t.Errorf("valid tag rejected: %v", err)
	}
}
