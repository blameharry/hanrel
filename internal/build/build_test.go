//go:build integration

package build_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/validate"
)

func run(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...) //nolint:gosec // G204: test helper, callers pass literal git/docker commands.
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repo makes a git repo on branch main holding files and returns its path and HEAD.
func repo(t *testing.T, files map[string][]byte) (string, string) {
	t.Helper()
	dir := t.TempDir()
	run(t, dir, "git", "init", "-q", "-b", "main")
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run(t, dir, "git", "add", ".")
	run(t, dir, "git", "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "init")
	return dir, run(t, dir, "git", "rev-parse", "HEAD")
}

func tag(t *testing.T) string {
	t.Helper()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	tag := "hanrel/buildtest:" + hex.EncodeToString(b)
	t.Cleanup(func() { _ = exec.Command("docker", "image", "rm", "-f", tag).Run() }) //nolint:gosec // G204: tag is generated above from random hex.
	return tag
}

// emptyTmp points os.TempDir at a fresh dir and fails the test if Build
// leaves anything behind in it.
func emptyTmp(t *testing.T) {
	t.Helper()
	d := t.TempDir()
	t.Setenv("TMPDIR", d)
	t.Cleanup(func() {
		if left, _ := os.ReadDir(d); len(left) != 0 {
			t.Errorf("temp dir not removed: %v", left)
		}
	})
}

func TestBuildLocalRepo(t *testing.T) {
	files := map[string][]byte{}
	for _, f := range []string{"server.js", "Dockerfile"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "test", "e2e", "testdata", "app", f)) //nolint:gosec // G304: fixed repo fixture path.
		if err != nil {
			t.Fatal(err)
		}
		files[f] = data
	}
	dir, head := repo(t, files)
	emptyTmp(t)
	img := tag(t)
	var log bytes.Buffer
	b := &build.Builder{AllowLocal: true}
	res, err := b.Build(context.Background(), build.Request{RepoURL: dir, Ref: "main", ImageTag: img, Log: &log})
	if err != nil {
		t.Fatalf("Build: %v\n%s", err, log.String())
	}
	if res.Commit != head || res.Image != img {
		t.Fatalf("got %+v, want commit %s image %s", res, head, img)
	}
	if log.Len() == 0 {
		t.Fatal("empty build log")
	}
	run(t, "", "docker", "image", "inspect", img)
}

func TestBuildNoDockerfile(t *testing.T) {
	dir, _ := repo(t, map[string][]byte{"README": []byte("hi\n")})
	emptyTmp(t)
	var log bytes.Buffer
	b := &build.Builder{AllowLocal: true}
	_, err := b.Build(context.Background(), build.Request{RepoURL: dir, Ref: "main", ImageTag: tag(t), Log: &log})
	if !errors.Is(err, build.ErrNoDockerfile) {
		t.Fatalf("got %v, want ErrNoDockerfile", err)
	}
}

func TestBuildRejectsHostileInput(t *testing.T) {
	_ = os.Remove("/tmp/pwn")
	private := func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
	}
	b := &build.Builder{Resolve: private}
	ctx := context.Background()
	cases := []build.Request{
		{RepoURL: "ext::sh -c touch /tmp/pwn", Ref: "main"},
		{RepoURL: "file:///tmp/x", Ref: "main"},
		{RepoURL: "https://internal.test/x", Ref: "main"},
		{RepoURL: "https://github.com/a/b.git", Ref: "--upload-pack=touch /tmp/pwn"},
	}
	for _, r := range cases {
		r.ImageTag, r.Log = "hanrel/x:y", &bytes.Buffer{}
		if _, err := b.Build(ctx, r); !errors.Is(err, validate.ErrInvalid) {
			t.Errorf("%+v: got %v, want ErrInvalid", r, err)
		}
	}
	if _, err := os.Stat("/tmp/pwn"); !os.IsNotExist(err) {
		t.Fatalf("/tmp/pwn exists: %v", err)
	}
}
