//go:build integration

package build_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/runtime"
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

// fixtureRepo copies testdata/fixtures/<name> (minus local node_modules and
// .next) into a git repo on branch main and returns its path.
func fixtureRepo(t *testing.T, name string) string {
	t.Helper()
	root := filepath.Join("testdata", "fixtures", name)
	files := map[string][]byte{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".next") {
			return filepath.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		data, err := os.ReadFile(p) //nolint:gosec // G304: walking a fixed repo fixture dir.
		files[rel] = data
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for rel := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for rel, data := range files {
		if err := os.WriteFile(filepath.Join(dir, rel), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run(t, dir, "git", "init", "-q", "-b", "main")
	commit(t, dir)
	return dir
}

func commit(t *testing.T, dir string) {
	t.Helper()
	run(t, dir, "git", "add", ".")
	run(t, dir, "git", "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "c")
}

// buildNext builds the fixture, checks the image config, runs it and checks
// GET / serves the page without an X-Powered-By header.
func buildNext(t *testing.T, fixture string) {
	t.Helper()
	dir := fixtureRepo(t, fixture)
	emptyTmp(t)
	img := tag(t)
	var log bytes.Buffer
	b := &build.Builder{AllowLocal: true}
	_, err := b.Build(t.Context(), build.Request{RepoURL: dir, Ref: "main", ImageTag: img, CacheKey: "t-" + randHex(t), SecretsHash: randHex(t), Env: map[string]string{"GREETING": "hi"}, Log: &log})
	if err != nil {
		t.Fatalf("Build: %v\n%s", err, log.String())
	}
	var cfg []struct {
		Config struct {
			User string
			Cmd  []string
		}
	}
	if err := json.Unmarshal([]byte(run(t, "", "docker", "image", "inspect", img)), &cfg); err != nil || len(cfg) != 1 {
		t.Fatalf("inspect: %v", err)
	}
	if c := cfg[0].Config; c.User != "node" || strings.Join(c.Cmd, " ") != "node server.js" {
		t.Fatalf("image config user %q cmd %q", c.User, c.Cmd)
	}
	rt, err := runtime.New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctr, err := rt.Run(t.Context(), runtime.RunSpec{Name: "hanrel-buildtest-" + randHex(t), Image: img, Port: 3000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background(), ctr.ID) })
	if err := rt.WaitHealthy(t.Context(), ctr.Addr, time.Minute); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get("http://" + ctr.Addr + "/") //nolint:gosec // G107: loopback address of the test container.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "hello next") {
		t.Fatalf("GET /: %d %s", resp.StatusCode, body)
	}
	if h := resp.Header.Get("X-Powered-By"); h != "" {
		t.Fatalf("X-Powered-By %q: the user's next.config was not applied", h)
	}
}

func TestDetectBuildNext(t *testing.T)   { buildNext(t, "next-npm") }
func TestDetectBuildNextTS(t *testing.T) { buildNext(t, "next-pnpm-ts") }

func TestWarmRebuildUsesCache(t *testing.T) {
	dir := fixtureRepo(t, "next-npm")
	b := &build.Builder{AllowLocal: true}
	key := "t-" + randHex(t)
	img := tag(t)
	timed := func() (string, time.Duration) {
		var log bytes.Buffer
		start := time.Now()
		if _, err := b.Build(t.Context(), build.Request{RepoURL: dir, Ref: "main", ImageTag: img, CacheKey: key, SecretsHash: "ab", Log: &log}); err != nil {
			t.Fatalf("Build: %v\n%s", err, log.String())
		}
		return log.String(), time.Since(start)
	}
	// A nonce in package.json makes the first build's install layer cold (it
	// runs npm ci into a fresh cache mount), so an earlier run cannot make it
	// look warm. Only app/page.tsx changes between the two builds.
	pkg := filepath.Join(dir, "package.json")
	data, err := os.ReadFile(pkg) //nolint:gosec // G304: the test's own temp repo.
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.Replace(data, []byte(`"fixture-next-npm"`), []byte(`"fixture-next-npm-`+randHex(t)+`"`), 1)
	if err := os.WriteFile(pkg, data, 0o600); err != nil { //nolint:gosec // G703: the test's own temp repo.
		t.Fatal(err)
	}
	page := filepath.Join(dir, "app", "page.tsx")
	edit := func(s string) {
		if err := os.WriteFile(page, []byte("export default function Page() {\n  return <h1>hello next "+s+"</h1>;\n}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		commit(t, dir)
	}
	edit(randHex(t))
	_, cold := timed()
	edit(randHex(t))
	log, warm := timed()
	t.Logf("cold %v, warm %v", cold, warm)
	if !installCached(t, log) {
		t.Errorf("install step not CACHED on the warm build:\n%s", log)
	}
	if warm >= cold {
		t.Errorf("warm build %v not faster than cold %v", warm, cold)
	}
}

// installCached reports whether the npm ci step was CACHED. buildx plain
// progress prints "#9 [deps 4/4] RUN ... npm ci" and later "#9 CACHED".
func installCached(t *testing.T, log string) bool {
	t.Helper()
	return stepCached(t, log, "deps", "npm ci")
}

// stepCached reports whether the RUN step in stage ending in cmd was CACHED.
func stepCached(t *testing.T, log, stage, cmd string) bool {
	t.Helper()
	step := regexp.MustCompile(`(?m)^(#\d+) \[` + stage + ` \d+/\d+\] RUN .*` + regexp.QuoteMeta(cmd) + `$`).FindStringSubmatch(log)
	if step == nil {
		t.Fatalf("no %q step in the build log:\n%s", cmd, log)
	}
	return strings.Contains(log, "\n"+step[1]+" CACHED\n")
}

// Two projects building identical package files must not share the install
// layer: BuildKit ignores cache mount ids in its layer cache key, so a shared
// layer would let one tenant's poisoned node_modules ship in another's image.
func TestCacheKeyIsolatesInstallLayer(t *testing.T) {
	dir := fixtureRepo(t, "next-npm")
	b := &build.Builder{AllowLocal: true}
	img := tag(t)
	buildWith := func(key string) string {
		var log bytes.Buffer
		if _, err := b.Build(t.Context(), build.Request{RepoURL: dir, Ref: "main", ImageTag: img, CacheKey: key, SecretsHash: "ab", Log: &log}); err != nil {
			t.Fatalf("Build: %v\n%s", err, log.String())
		}
		return log.String()
	}
	buildWith("t-" + randHex(t))
	if log := buildWith("t-" + randHex(t)); installCached(t, log) {
		t.Errorf("a second cache key reused the first key's install layer:\n%s", log)
	}
}

const buildSecret = "buildsecretvalue"

// buildStatic builds the fixture repo at dir and returns the build log.
func buildStatic(t *testing.T, dir, img, key string, env map[string]string) (string, error) {
	t.Helper()
	var log bytes.Buffer
	b := &build.Builder{AllowLocal: true}
	_, err := b.Build(t.Context(), build.Request{RepoURL: dir, Ref: "main", ImageTag: img, CacheKey: key, SecretsHash: randHex(t), Env: env, Log: &log})
	return log.String(), err
}

// serveStatic runs img with PORT=3000, as deploy does, and returns a GET helper.
func serveStatic(t *testing.T, img string) func(path string) (int, string) {
	t.Helper()
	rt, err := runtime.New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctr, err := rt.Run(t.Context(), runtime.RunSpec{Name: "hanrel-buildtest-" + randHex(t), Image: img, Port: 3000, Env: map[string]string{"PORT": "3000"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background(), ctr.ID) })
	if err := rt.WaitHealthy(t.Context(), ctr.Addr, time.Minute); err != nil {
		out, _ := exec.Command("docker", "logs", ctr.ID).CombinedOutput() //nolint:gosec // G204: container ID from the runtime.
		t.Fatalf("%v\n%s", err, out)
	}
	return func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get("http://" + ctr.Addr + path) //nolint:gosec // G107: loopback address of the test container.
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		if v := resp.Header.Get("Server"); v != "nginx" {
			t.Errorf("GET %s: Server %q, want bare nginx (server_tokens off)", path, v)
		}
		return resp.StatusCode, string(body)
	}
}

func TestDetectBuildViteSPA(t *testing.T) {
	dir := fixtureRepo(t, "vite-spa")
	emptyTmp(t)
	img := tag(t)
	if log, err := buildStatic(t, dir, img, "t-"+randHex(t), map[string]string{"BUILD_SECRET": buildSecret}); err != nil {
		t.Fatalf("Build: %v\n%s", err, log)
	}
	if u := run(t, "", "docker", "image", "inspect", "-f", "{{.Config.User}}", img); u != "101" {
		t.Errorf("image user %q, want nginx-unprivileged's 101", u)
	}
	get := serveStatic(t, img)
	code, index := get("/")
	if code != 200 || !strings.Contains(index, "hello vite") {
		t.Fatalf("GET /: %d %s", code, index)
	}
	if code, body := get("/some/deep/route"); code != 200 || body != index {
		t.Fatalf("GET /some/deep/route: %d %s, want the index.html body", code, body)
	}
	if code, body := get("/secret-ok.txt"); code != 200 || body != "ok\n" {
		t.Fatalf("GET /secret-ok.txt: %d %q", code, body)
	}
}

func TestStaticBuildSecret(t *testing.T) {
	dir := fixtureRepo(t, "vite-spa")
	img := tag(t)
	log, err := buildStatic(t, dir, img, "t-"+randHex(t), map[string]string{"BUILD_SECRET": buildSecret})
	if err != nil {
		t.Fatalf("Build: %v\n%s", err, log)
	}
	if strings.Contains(log, buildSecret) {
		t.Error("build log contains the secret")
	}
	cmd := exec.Command("docker", "image", "save", img) //nolint:gosec // G204: tag is random hex from tag().
	var saved bytes.Buffer
	cmd.Stdout = &saved
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(saved.Bytes(), []byte(buildSecret)) {
		t.Error("docker image save output contains the secret")
	}
	if h := run(t, "", "docker", "history", "--no-trunc", img); strings.Contains(h, buildSecret) {
		t.Error("image history contains the secret")
	}
	// The fixture's build script exits 1 without the secret, so this proves
	// the secret is what reached the build.
	if log, err := buildStatic(t, dir, tag(t), "t-"+randHex(t), nil); err == nil {
		t.Fatalf("build without BUILD_SECRET succeeded:\n%s", log)
	}
}

func TestDetectBuildPlainStatic(t *testing.T) {
	dir := fixtureRepo(t, "plain-static")
	// A symlink to a dotfile must not serve it under another name.
	if err := os.Symlink(".env", filepath.Join(dir, "env.txt")); err != nil {
		t.Fatal(err)
	}
	commit(t, dir)
	if ls := strings.Fields(run(t, dir, "git", "ls-files")); !slices.Contains(ls, ".env") || !slices.Contains(ls, ".hidden") {
		t.Fatalf("fixture dotfiles not committed (a global gitignore?): %v", ls)
	}
	emptyTmp(t)
	img := tag(t)
	if log, err := buildStatic(t, dir, img, "t-"+randHex(t), nil); err != nil {
		t.Fatalf("Build: %v\n%s", err, log)
	}
	get := serveStatic(t, img)
	if code, body := get("/"); code != 200 || !strings.Contains(body, "hello static") {
		t.Fatalf("GET /: %d %s", code, body)
	}
	for _, p := range []string{"/.git/HEAD", "/.env", "/.hidden", "/%2eenv", "/sub/../.env"} {
		if code, body := get(p); code != 404 {
			t.Errorf("GET %s: %d %q, want 404", p, code, body)
		}
	}
	// disable_symlinks refuses it, so try_files falls back to index.html.
	if code, body := get("/env.txt"); strings.Contains(body, "X=1") {
		t.Errorf("GET /env.txt (symlink to .env) served the dotfile: %d %q", code, body)
	}
	ls := strings.Fields(run(t, "", "docker", "run", "--rm", "--entrypoint", "ls", img, "-a", "/usr/share/nginx/html"))
	if slices.Contains(ls, ".git") || !slices.Contains(ls, ".env") || !slices.Contains(ls, "env.txt") {
		t.Errorf("image must have .env and env.txt (so the 404s above mean something) and no .git: %v", ls)
	}
}

// The static template's install layer is keyed by project too (see
// TestCacheKeyIsolatesInstallLayer).
func TestStaticCacheKeyIsolatesInstallLayer(t *testing.T) {
	dir := fixtureRepo(t, "vite-spa")
	img := tag(t)
	env := map[string]string{"BUILD_SECRET": buildSecret}
	key := "t-" + randHex(t)
	if log, err := buildStatic(t, dir, img, key, env); err != nil {
		t.Fatalf("Build: %v\n%s", err, log)
	}
	// Same key again: cached, so the check below is not vacuous.
	log, err := buildStatic(t, dir, img, key, env)
	if err != nil {
		t.Fatalf("Build: %v\n%s", err, log)
	}
	if !stepCached(t, log, "build", "yarn install --frozen-lockfile") {
		t.Errorf("same key did not reuse its install layer:\n%s", log)
	}
	log, err = buildStatic(t, dir, img, "t-"+randHex(t), env)
	if err != nil {
		t.Fatalf("Build: %v\n%s", err, log)
	}
	if stepCached(t, log, "build", "yarn install --frozen-lockfile") {
		t.Errorf("a second cache key reused the first key's install layer:\n%s", log)
	}
}

// railpackBuilder is a Builder with a runtime, so Railpack repos build.
func railpackBuilder(t *testing.T) (*build.Builder, *runtime.Runtime) {
	t.Helper()
	rt, err := runtime.New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return &build.Builder{AllowLocal: true, Runtime: rt}, rt
}

// buildRailpack builds with a project env set: Railpack builds skip it
// (owner ruling), say so by key in the log, and still succeed.
func buildRailpack(t *testing.T, b *build.Builder, dir, img, key string) (string, error) {
	t.Helper()
	var log bytes.Buffer
	env := map[string]string{"RAILPACK_ENV": "railpack-env-" + randHex(t)}
	_, err := b.Build(t.Context(), build.Request{RepoURL: dir, Ref: "main", ImageTag: img, CacheKey: key, SecretsHash: randHex(t), Env: env, Log: &log})
	if err == nil {
		if !strings.Contains(log.String(), "hanrel: env vars RAILPACK_ENV are available to the running app, not during Railpack builds") {
			t.Errorf("no env skip line in the build log:\n%s", log.String())
		}
		if strings.Contains(log.String(), env["RAILPACK_ENV"]) {
			t.Error("build log contains the env value")
		}
	}
	return log.String(), err
}

// railpackServes builds the fixture, runs it as deploy does (PORT=3000) and
// checks GET / answers "hello <name>".
func railpackServes(t *testing.T, fixture, name string) {
	dir := fixtureRepo(t, fixture)
	emptyTmp(t)
	b, rt := railpackBuilder(t)
	// serve's layout: a WorkDir that does not exist yet, removed empty after.
	b.WorkDir = filepath.Join(t.TempDir(), "builds")
	t.Cleanup(func() {
		if left, _ := os.ReadDir(b.WorkDir); len(left) != 0 {
			t.Errorf("work dir not emptied: %v", left)
		}
	})
	img := tag(t)
	if log, err := buildRailpack(t, b, dir, img, "t-"+randHex(t)); err != nil {
		t.Fatalf("Build: %v\n%s", err, log)
	}
	ctr, err := rt.Run(t.Context(), runtime.RunSpec{Name: "hanrel-buildtest-" + randHex(t), Image: img, Port: 3000, Env: map[string]string{"PORT": "3000"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background(), ctr.ID) })
	if err := rt.WaitHealthy(t.Context(), ctr.Addr, time.Minute); err != nil {
		out, _ := exec.Command("docker", "logs", ctr.ID).CombinedOutput() //nolint:gosec // G204: container ID from the runtime.
		t.Fatalf("%v\n%s", err, out)
	}
	resp, err := http.Get("http://" + ctr.Addr + "/") //nolint:gosec // G107: loopback address of the test container.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "hello "+name) {
		t.Fatalf("GET /: %d %q, want hello %s", resp.StatusCode, body, name)
	}
}

func TestRailpackPython(t *testing.T) { railpackServes(t, "python-http", "python") }
func TestRailpackGo(t *testing.T)     { railpackServes(t, "go-http", "go") }
func TestRailpackNode(t *testing.T)   { railpackServes(t, "node-http", "node") }

func TestRailpackUnplannable(t *testing.T) {
	dir := fixtureRepo(t, "unplannable")
	b, _ := railpackBuilder(t)
	log, err := buildRailpack(t, b, dir, tag(t), "t-"+randHex(t))
	if !errors.Is(err, build.ErrNoBuildPlan) {
		t.Fatalf("err %v, want ErrNoBuildPlan\n%s", err, log)
	}
	t.Logf("error shown to the user: %v", err)
}

// railpackStepCached reports whether the plan step running cmd was CACHED.
// The frontend names exec steps by their command: "#12 npm install".
func railpackStepCached(t *testing.T, log, cmd string) bool {
	t.Helper()
	m := regexp.MustCompile(`(?m)^(#\d+) ` + regexp.QuoteMeta(cmd) + `$`).FindStringSubmatch(log)
	if m == nil {
		t.Fatalf("no %q step in the build log:\n%s", cmd, log)
	}
	return strings.Contains(log, "\n"+m[1]+" CACHED\n")
}

// The Railpack frontend's cache-key only names cache mounts, so the plan
// carries the project in every step (see TestCacheKeyIsolatesInstallLayer).
func TestRailpackCacheKeyIsolatesInstallLayer(t *testing.T) {
	dir := fixtureRepo(t, "node-http")
	b, _ := railpackBuilder(t)
	img := tag(t)
	key := "t-" + randHex(t)
	for i := range 2 {
		log, err := buildRailpack(t, b, dir, img, key)
		if err != nil {
			t.Fatalf("Build: %v\n%s", err, log)
		}
		// Same key again: cached, so the check below is not vacuous.
		if i == 1 && !railpackStepCached(t, log, "npm install") {
			t.Errorf("same key did not reuse its install layer:\n%s", log)
		}
	}
	log, err := buildRailpack(t, b, dir, img, "t-"+randHex(t))
	if err != nil {
		t.Fatalf("Build: %v\n%s", err, log)
	}
	if railpackStepCached(t, log, "npm install") {
		t.Errorf("a second cache key reused the first key's install layer:\n%s", log)
	}
}

// TestDetectBuildBun: a bun project gets bun from its GitHub release,
// checked against the sha256 in pins.go, and builds with it.
func TestDetectBuildBun(t *testing.T) {
	dir, _ := repo(t, map[string][]byte{
		"package.json": []byte(`{"name":"fixture-bun","private":true,"type":"module","packageManager":"bun@1.4.5","scripts":{"build":"vite build"},"devDependencies":{"vite":"8.4.2"}}`),
		"index.html":   []byte("<!doctype html><title>bun</title><p>hello bun</p>\n"),
	})
	img := tag(t)
	log, err := buildStatic(t, dir, img, "t-"+randHex(t), nil)
	if err != nil {
		t.Fatalf("Build: %v\n%s", err, log)
	}
	if !strings.Contains(log, "hanrel: detected static (bun)") {
		t.Errorf("not detected as a bun static build:\n%s", log)
	}
	if code, body := serveStatic(t, img)("/"); code != 200 || !strings.Contains(body, "hello bun") {
		t.Fatalf("GET /: %d %s", code, body)
	}
}

// TestBuildersIdleStop builds through a team builder (the product path:
// Scope, Acquire, the builder's buildx name, --load), then checks the idle
// stop: a builder with a holder stays up, and once released it is stopped
// within IdleStop plus one tick.
func TestBuildersIdleStop(t *testing.T) {
	rt, err := runtime.New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	bk := &build.Builders{Runtime: rt, ConfDir: filepath.Join(t.TempDir(), "buildkit"), IdleStop: 2 * time.Second}
	if err := bk.WriteConfig(rt.Rootless()); err != nil {
		t.Fatal(err)
	}
	s := build.Scope{Kind: build.ScopeTeam, ID: "itest_" + randHex(t)[:8]}
	name, err := s.Name()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := rt.RemoveBuilder(context.Background(), name); err != nil {
			t.Errorf("RemoveBuilder: %v", err)
		}
	})
	running := func() bool {
		t.Helper()
		_, up, err := rt.Inspect(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		return up
	}

	dir, _ := repo(t, map[string][]byte{"Dockerfile": []byte("FROM alpine:3\nRUN echo built > /built\n")})
	img := tag(t)
	var log bytes.Buffer
	b := &build.Builder{AllowLocal: true, Builders: bk}
	if _, err := b.Build(t.Context(), build.Request{RepoURL: dir, Ref: "main", ImageTag: img, CacheKey: "p_test", Scope: s, Log: &log}); err != nil {
		t.Fatalf("Build: %v\n%s", err, log.String())
	}
	if !strings.Contains(log.String(), name) {
		t.Errorf("build log does not name the builder %s:\n%s", name, log.String())
	}
	if out := run(t, "", "docker", "run", "--rm", img, "cat", "/built"); out != "built" {
		t.Errorf("image /built = %q", out)
	}

	_, release, err := bk.Acquire(t.Context(), s, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go bk.Run(ctx)
	time.Sleep(3 * bk.IdleStop) // at least two ticks past IdleStop
	if !running() {
		t.Fatal("builder stopped while a holder had not released it")
	}
	release()
	release() // a second release is a no-op
	deadline := time.Now().Add(70 * time.Second)
	for running() {
		if time.Now().After(deadline) {
			t.Fatal("idle builder still running 70 s after release")
		}
		time.Sleep(500 * time.Millisecond)
	}
	// The next Acquire starts it again.
	_, release, err = bk.Acquire(t.Context(), s, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if !running() {
		t.Error("Acquire did not restart the stopped builder")
	}
}

// itestBuilders returns Builders on the test daemon with a private ConfDir.
func itestBuilders(t *testing.T) (*build.Builders, *runtime.Runtime) {
	t.Helper()
	rt, err := runtime.New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	bk := &build.Builders{Runtime: rt, ConfDir: filepath.Join(t.TempDir(), "buildkit"), IdleStop: time.Hour}
	if err := bk.WriteConfig(rt.Rootless()); err != nil {
		t.Fatal(err)
	}
	return bk, rt
}

// builderLeft lists what is left of builder name: its container, its state
// volume and its buildx entry in bk's ConfDir.
func builderLeft(t *testing.T, bk *build.Builders, name string) []string {
	t.Helper()
	var left []string
	if out, err := exec.Command("docker", "container", "inspect", name).CombinedOutput(); err == nil { //nolint:gosec // G204: test, name from Scope.Name
		left = append(left, "container")
	} else if !strings.Contains(string(out), "No such") {
		t.Fatalf("inspect %s: %v\n%s", name, err, out)
	}
	if out, err := exec.Command("docker", "volume", "inspect", name+"-state").CombinedOutput(); err == nil { //nolint:gosec // G204: as above
		left = append(left, "volume")
	} else if !strings.Contains(string(out), "no such") && !strings.Contains(string(out), "No such") {
		t.Fatalf("inspect %s-state: %v\n%s", name, err, out)
	}
	cmd := exec.Command("docker", "buildx", "ls", "--format", "{{.Name}}")
	cmd.Env = append(os.Environ(), "BUILDX_CONFIG="+filepath.Join(bk.ConfDir, "buildx"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("buildx ls: %v\n%s", err, out)
	}
	if slices.Contains(strings.Fields(string(out)), name) {
		left = append(left, "buildx")
	}
	return left
}

// cancelAt cancels a context once the log it collects contains marker.
type cancelAt struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	marker string
	cancel context.CancelFunc
}

func (c *cancelAt) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.buf.Write(p)
	if strings.Contains(c.buf.String(), c.marker) {
		c.cancel()
	}
	return len(p), nil
}

func TestForkBuilderRemoved(t *testing.T) {
	bk, rt := itestBuilders(t)
	s := build.Scope{Kind: build.ScopeFork, ID: "d_" + randHex(t)[:8]}
	name, err := s.Name()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.RemoveBuilder(context.Background(), name) })

	got, release, err := bk.Acquire(t.Context(), s, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if got != name {
		t.Fatalf("Acquire = %q, want %q", got, name)
	}
	if left := builderLeft(t, bk, name); len(left) != 3 {
		t.Fatalf("while held: %v, want container, volume and buildx", left)
	}
	release()
	if left := builderLeft(t, bk, name); len(left) != 0 {
		t.Fatalf("after release: %v left", left)
	}

	// A build whose ctx is cancelled mid step removes it too.
	dir, _ := repo(t, map[string][]byte{"Dockerfile": []byte("FROM alpine:3\nRUN sleep 60\n")})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	log := &cancelAt{marker: "sleep 60", cancel: cancel}
	b := &build.Builder{AllowLocal: true, Builders: bk}
	_, err = b.Build(ctx, build.Request{RepoURL: dir, Ref: "main", ImageTag: tag(t), CacheKey: "p_test", Scope: s, Log: log})
	if err == nil || ctx.Err() == nil {
		t.Fatalf("Build = %v, ctx %v; want a cancelled build\n%s", err, ctx.Err(), log.buf.String())
	}
	if !strings.Contains(log.buf.String(), name) {
		t.Fatalf("build did not reach %s:\n%s", name, log.buf.String())
	}
	if left := builderLeft(t, bk, name); len(left) != 0 {
		t.Fatalf("after a cancelled build: %v left", left)
	}
}

func TestCleanupRemovesForkLeftovers(t *testing.T) {
	bk, rt := itestBuilders(t)
	n := randHex(t)[:8]
	fork, team, preview := build.Scope{Kind: build.ScopeFork, ID: "d_" + n}, build.Scope{Kind: build.ScopeTeam, ID: "itest_" + n}, build.Scope{Kind: build.ScopePreview, ID: "p_" + n}
	names := map[build.Scope]string{}
	for _, s := range []build.Scope{fork, team, preview} {
		name, err := s.Name()
		if err != nil {
			t.Fatal(err)
		}
		names[s] = name
		t.Cleanup(func() {
			if err := rt.RemoveBuilder(context.Background(), name); err != nil {
				t.Errorf("RemoveBuilder %s: %v", name, err)
			}
		})
		_, release, err := bk.Acquire(t.Context(), s, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if s != fork {
			release()
		}
	}
	// A fresh Builders, as at serve startup after a crash, sharing ConfDir.
	fresh := &build.Builders{Runtime: rt, ConfDir: bk.ConfDir, IdleStop: time.Hour}
	if err := fresh.Cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if left := builderLeft(t, bk, names[fork]); len(left) != 0 {
		t.Errorf("fork builder after Cleanup: %v left", left)
	}
	for _, s := range []build.Scope{team, preview} {
		if left := builderLeft(t, bk, names[s]); len(left) != 3 {
			t.Errorf("%s builder after Cleanup: %v, want container, volume and buildx", s.Kind, left)
		}
	}
}
