//go:build integration

package build_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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
	res, err := b.Build(context.Background(), build.Request{RepoURL: dir, Ref: "main", ImageTag: img, CacheKey: "p_test", Log: &log})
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
	_, err := b.Build(context.Background(), build.Request{RepoURL: dir, Ref: "main", ImageTag: tag(t), CacheKey: "p_test", Log: &log})
	if !errors.Is(err, build.ErrNoBuildPlan) {
		t.Fatalf("got %v, want ErrNoBuildPlan", err)
	}
	if !strings.Contains(log.String(), "hanrel: detected railpack") {
		t.Fatalf("log lacks detection line: %q", log.String())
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
		r.ImageTag, r.CacheKey, r.Log = "hanrel/x:y", "p_test", &bytes.Buffer{}
		if _, err := b.Build(ctx, r); !errors.Is(err, validate.ErrInvalid) {
			t.Errorf("%+v: got %v, want ErrInvalid", r, err)
		}
	}
	if _, err := os.Stat("/tmp/pwn"); !os.IsNotExist(err) {
		t.Fatalf("/tmp/pwn exists: %v", err)
	}
}

// busybox is the test probe base image, pinned by multi-arch index digest.
const busybox = "busybox:1.37.0@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028"

func randHex(t *testing.T) string {
	t.Helper()
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func TestBuildSecretNotInImage(t *testing.T) {
	const secret = "s3cr3tvalue"
	// The Dockerfile checks the secret's sha256, not the secret itself: a
	// literal in the RUN line would land in docker history on its own.
	sum := sha256.Sum256([]byte(secret))
	// The nonce keeps an earlier run's cached layer from hiding a wrong secret.
	df := "FROM " + busybox + "\nRUN --mount=type=secret,id=TOKEN,env=TOKEN true " + randHex(t) + " && test \"$(printf %s \"$TOKEN\" | sha256sum | cut -c1-64)\" = " + hex.EncodeToString(sum[:]) + " && echo ok > /ok\n"
	dir, _ := repo(t, map[string][]byte{"Dockerfile": []byte(df)})
	emptyTmp(t)
	img := tag(t)
	var log bytes.Buffer
	b := &build.Builder{AllowLocal: true}
	if _, err := b.Build(t.Context(), build.Request{RepoURL: dir, Ref: "main", ImageTag: img, CacheKey: "p_test", Env: map[string]string{"TOKEN": "wrong"}, Log: &log}); err == nil {
		t.Fatal("build with the wrong secret succeeded: the secret never reached RUN")
	}
	log.Reset()
	if _, err := b.Build(t.Context(), build.Request{RepoURL: dir, Ref: "main", ImageTag: img, CacheKey: "p_test", Env: map[string]string{"TOKEN": secret}, Log: &log}); err != nil {
		t.Fatalf("Build: %v\n%s", err, log.String())
	}
	if strings.Contains(log.String(), secret) {
		t.Error("build log contains the secret")
	}
	saved, err := exec.Command("docker", "image", "save", img).Output() //nolint:gosec // G204: img is generated by tag().
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(saved, []byte(secret)) {
		t.Error("docker image save output contains the secret")
	}
	if h := run(t, "", "docker", "history", "--no-trunc", img); strings.Contains(h, secret) {
		t.Errorf("docker history contains the secret:\n%s", h)
	}
}

// Cancelling a build must stop the BuildKit solve, not just the buildx
// client: a RUN left running would finish and write into the cache mount.
func TestBuildCancelStopsBuildKit(t *testing.T) {
	id := "cancel-" + randHex(t)
	mount := "--mount=type=cache,id=" + id + ",target=/c"
	// The mount id is not part of BuildKit's layer cache key, so it is also
	// echoed into each command: otherwise an earlier run's cached layer would
	// skip the RUN and the test would prove nothing.
	slow, _ := repo(t, map[string][]byte{"Dockerfile": []byte("FROM " + busybox + "\nRUN " + mount + " true " + id + " && sleep 8 && touch /c/done\n")})
	check, _ := repo(t, map[string][]byte{"Dockerfile": []byte("FROM " + busybox + "\nRUN " + mount + " true " + id + " && test ! -e /c/done\n")})
	b := &build.Builder{AllowLocal: true}

	// Cancel 2s after the RUN step starts, so a slow base image pull cannot
	// make the cancel land before the sleep is running.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	log := &watchLog{needle: "sleep 8", seen: make(chan struct{})}
	errc := make(chan error, 1)
	go func() {
		_, err := b.Build(ctx, build.Request{RepoURL: slow, Ref: "main", ImageTag: tag(t), CacheKey: "p_test", Log: log})
		errc <- err
	}()
	select {
	case <-log.seen:
	case err := <-errc:
		t.Fatalf("build ended before its RUN step: %v\n%s", err, log)
	case <-time.After(2 * time.Minute):
		t.Fatalf("RUN step never started:\n%s", log)
	}
	time.Sleep(2 * time.Second)
	cancel()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatalf("cancelled build succeeded:\n%s", log)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Build did not return within 10s of cancel")
	}
	time.Sleep(10 * time.Second) // long enough for an orphaned sleep 8 to finish
	var out bytes.Buffer
	if _, err := b.Build(t.Context(), build.Request{RepoURL: check, Ref: "main", ImageTag: tag(t), CacheKey: "p_test", Log: &out}); err != nil {
		t.Fatalf("/c/done exists, BuildKit kept running after cancel: %v\n%s", err, out.String())
	}
}

// watchLog is a concurrency safe build log that closes seen once needle appears.
type watchLog struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	needle string
	seen   chan struct{}
	done   bool
}

func (w *watchLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.buf.Write(p)
	if !w.done && strings.Contains(w.buf.String(), w.needle) {
		w.done = true
		close(w.seen)
	}
	return n, err
}

func (w *watchLog) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}
