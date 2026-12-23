package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/build"
)

func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...) //nolint:gosec // G204: test literals
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestUploadFiles(t *testing.T) {
	files := map[string]string{
		".gitignore": "*.log\n/dist\n!keep.log\n", "app/.gitignore": "local\n",
		".dockerignore": "docs\nDockerfile\nhanrel.yaml\n**/*.md\n!README.md\n",
		"Dockerfile":    "FROM x", "hanrel.yaml": "services: []", "README.md": "", "CHANGES.md": "",
		"index.js": "", "debug.log": "", "keep.log": "", "dist/out.js": "", "docs/a.txt": "", "app/main.js": "", "app/local": "",
		".env": "SECRET=1", ".envrc": "export SECRET=3", "app/.env.production": "SECRET=2", "node_modules/x/index.js": "", "app/node_modules/y.js": "", "with space\tand é.txt": "",
	}
	want := []string{".dockerignore", ".gitignore", "Dockerfile", "README.md", "app/.gitignore", "app/main.js", "hanrel.yaml", "index.js", "keep.log", "with space\tand é.txt"}
	check := func(t *testing.T, dir string, want []string) {
		t.Helper()
		var notes []string
		got, err := uploadFiles(dir, func(n string) { notes = append(notes, n) })
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("files = %q, %v\nwant    %q", got, err, want)
		}
		n := strings.Join(notes, "\n")
		for _, say := range []string{".env, .envrc, app/.env.production", "2 files in node_modules", "2 files that .dockerignore names"} {
			if !strings.Contains(n, say) {
				t.Errorf("no word of %q in %q", say, n)
			}
		}
		if strings.Contains(n, "SECRET") {
			t.Errorf("notes: %q", n)
		}
	}
	t.Run("no repo", func(t *testing.T) {
		dir := tree(t, files)
		check(t, dir, want)
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			t.Error("made a repo in the user's directory")
		}
	})
	t.Run("repo", func(t *testing.T) {
		dir := tree(t, files)
		gitIn(t, dir, "init", "-q")
		gitIn(t, dir, "add", "-f", ".") // even what is ignored, .env and node_modules
		gitIn(t, dir, "commit", "-q", "-m", "x")
		if err := os.Remove(filepath.Join(dir, "index.js")); err != nil {
			t.Fatal(err)
		}
		// Tracked files go although .gitignore names them, as with git.
		tracked := append(slices.DeleteFunc(slices.Clone(want), func(n string) bool { return n == "index.js" }), "app/local", "debug.log", "dist/out.js")
		slices.Sort(tracked)
		check(t, dir, tracked)
		t.Setenv("GIT_DIR", "/nonexistent")
		check(t, dir, tracked)
	})
	if _, err := uploadFiles(filepath.Join(t.TempDir(), "nope"), nil); err == nil {
		t.Error("a missing directory")
	}
}

func TestDeployDir(t *testing.T) {
	dir := tree(t, map[string]string{"index.js": "hello", "run.sh": "#!/bin/sh"})
	if err := os.Chmod(filepath.Join(dir, "run.sh"), 0o700); err != nil { //nolint:gosec // G302: an executable
		t.Fatal(err)
	}
	if err := os.Symlink("index.js", filepath.Join(dir, "main.js")); err != nil {
		t.Fatal(err)
	}
	var got []string
	work := t.TempDir()
	answer := func(w http.ResponseWriter) {
		w.WriteHeader(202)
		_, _ = io.WriteString(w, `{"deploys":[{"id":"d_1","status":"building"}],"host":"shop-git-local.example.test"}`)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.String()+" "+r.Header.Get("Content-Type"))
		up, err := build.Unpack(r.Context(), work, r.Body) // what the server does
		if err != nil {
			t.Error(err)
		}
		//nolint:gosec // G304: the test's own temp dir
		if b, err := os.ReadFile(filepath.Join(up, "main.js")); err != nil || string(b) != "hello" {
			t.Errorf("main.js: %q %v", b, err)
		}
		if fi, err := os.Stat(filepath.Join(up, "run.sh")); err != nil || fi.Mode().Perm() != 0o755 {
			t.Errorf("run.sh: %v %v", fi, err)
		}
		answer(w)
	}))
	defer srv.Close()
	t.Setenv("HANREL_URL", srv.URL)
	t.Setenv("HANREL_TOKEN", "tok")
	var errOut strings.Builder
	for _, args := range [][]string{{"--dir", dir}, {"--dir", dir, "--prod", "--service", "api"}} {
		if err := run(append([]string{"deploy", "shop"}, args...), nil, io.Discard, &errOut); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if want := []string{"POST /api/projects/shop/uploads? application/gzip", "POST /api/projects/shop/uploads?environment=production&service=api application/gzip"}; !slices.Equal(got, want) {
		t.Errorf("requests = %q", got)
	}
	if !strings.Contains(errOut.String(), "preview: shop-git-local.example.test") {
		t.Errorf("told the user %q", errOut.String())
	}
	for _, args := range [][]string{{"--prod"}, {"--dir", dir, "--ref", "main"}, {"--dir", dir, "--all"}, {"--dir", dir, "--service", "api"}} {
		if err := run(append([]string{"deploy", "shop"}, args...), nil, io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// The server's reason reaches the user although it stopped reading early.
func TestDeployDirRefused(t *testing.T) {
	big := make([]byte, 8<<20)
	_, _ = rand.Read(big) // it does not compress
	dir := tree(t, map[string]string{"big": string(big)})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(403)
		_, _ = io.WriteString(w, `{"error":"token lacks deploys:upload"}`)
	}))
	defer srv.Close()
	t.Setenv("HANREL_URL", srv.URL)
	t.Setenv("HANREL_TOKEN", "tok")
	if err := run([]string{"deploy", "shop", "--dir", dir}, nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "deploys:upload") {
		t.Fatalf("error = %v", err)
	}
	if err := run([]string{"deploy", "shop", "--dir", t.TempDir()}, nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "nothing to upload") {
		t.Fatalf("empty: %v", err)
	}
}

// The archive tells nothing about the machine it was made on.
func TestPackUploadIsAnonymous(t *testing.T) {
	r, w := io.Pipe()
	go func() { _ = w.CloseWithError(packUpload(w, tree(t, map[string]string{"a": "x"}), []string{"a"})) }()
	gz, err := gzip.NewReader(r)
	if err != nil {
		t.Fatal(err)
	}
	h, err := tar.NewReader(gz).Next()
	if err != nil || h.Uid != 0 || h.Uname != "" || h.Gname != "" || h.ModTime.Unix() > 0 {
		t.Fatalf("header = %s %v", fmt.Sprintf("%+v", h), err)
	}
}
