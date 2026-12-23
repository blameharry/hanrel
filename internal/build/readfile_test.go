package build

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/validate"
)

func gitRepo(t *testing.T, prepare func(dir string)) (dir, head string) {
	t.Helper()
	dir = t.TempDir()
	prepare(dir)
	var out []byte
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "c"}, {"rev-parse", "HEAD"}} {
		cmd := exec.Command("git", args...) //nolint:gosec // G204: fixed binary, no shell, test literals
		cmd.Dir = dir
		var err error
		if out, err = cmd.Output(); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	return dir, strings.TrimSpace(string(out))
}

func TestReadFile(t *testing.T) {
	write := func(name, body string) func(string) {
		return func(dir string) {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	b := &Builder{AllowLocal: true, WorkDir: t.TempDir()}
	read := func(dir, want string) (string, string, bool, error) {
		data, commit, ok, err := b.ReadFile(t.Context(), Request{RepoURL: dir, Ref: "main", WantCommit: want}, "hanrel.yaml", 100)
		return string(data), commit, ok, err
	}

	dir, head := gitRepo(t, write("hanrel.yaml", "services: []\n"))
	if data, commit, ok, err := read(dir, head); err != nil || !ok || data != "services: []\n" || commit != head {
		t.Fatalf("read = %q %q %v %v", data, commit, ok, err)
	}
	if _, _, _, err := read(dir, strings.Repeat("a", 40)); err == nil || !strings.Contains(err.Error(), "not the expected") {
		t.Fatalf("another commit: %v", err)
	}
	dir, head = gitRepo(t, write("other", "x"))
	if _, commit, ok, err := read(dir, ""); err != nil || ok || commit != head {
		t.Fatalf("no file: %q %v %v", commit, ok, err)
	}
	dir, _ = gitRepo(t, write("hanrel.yaml", strings.Repeat("x", 101)))
	if _, _, _, err := read(dir, ""); !errors.Is(err, validate.ErrInvalid) || !strings.Contains(err.Error(), "larger than 100 bytes") {
		t.Fatalf("too large: %v", err)
	}
	// Neither a link to a host file nor a directory is read.
	dir, _ = gitRepo(t, func(dir string) {
		if err := os.Symlink("/etc/passwd", filepath.Join(dir, "hanrel.yaml")); err != nil {
			t.Fatal(err)
		}
	})
	if _, _, _, err := read(dir, ""); !errors.Is(err, validate.ErrInvalid) {
		t.Fatalf("symlink: %v", err)
	}
	dir, _ = gitRepo(t, func(dir string) {
		if err := os.Mkdir(filepath.Join(dir, "hanrel.yaml"), 0o700); err != nil {
			t.Fatal(err)
		}
		write("hanrel.yaml/x", "x")(dir)
	})
	if _, _, _, err := read(dir, ""); !errors.Is(err, validate.ErrInvalid) {
		t.Fatalf("directory: %v", err)
	}
	if left, err := os.ReadDir(b.WorkDir); err != nil || len(left) != 0 {
		t.Fatalf("temp dirs left: %v %v", left, err)
	}
	if _, _, _, err := (&Builder{}).ReadFile(t.Context(), Request{RepoURL: dir, Ref: "main"}, "hanrel.yaml", 100); !errors.Is(err, validate.ErrInvalid) {
		t.Fatalf("a local path without AllowLocal: %v", err)
	}
}
