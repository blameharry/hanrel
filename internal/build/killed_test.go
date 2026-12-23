package build

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestKilledBuildLeavesNoSecret kills hanrel in the middle of a build, as an
// OOM kill or a power cut does: no defer runs. No env value may be on disk.
func TestKilledBuildLeavesNoSecret(t *testing.T) {
	const secret = "value-that-must-not-hit-the-disk"
	if work := os.Getenv("HANREL_TEST_KILLED_BUILD"); work != "" { // the child
		b := &Builder{AllowLocal: true, WorkDir: work}
		_, err := b.Build(t.Context(), Request{RepoURL: os.Getenv("HANREL_TEST_REPO"), Ref: "main", ImageTag: "hanrel/t:1", CacheKey: "k", SecretsHash: "00", Env: map[string]string{"GREETING": secret}})
		t.Fatalf("the build ended: %v", err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "x"}} {
		git := exec.Command("git", args...) //nolint:gosec // G204: literals above
		git.Dir = dir
		if out, err := git.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	bin, work := t.TempDir(), filepath.Join(t.TempDir(), "builds")
	started := filepath.Join(bin, "started")
	// Stands in for docker: says what it got, then hangs like a long build.
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >" + started + ".tmp && env >>" + started + ".tmp && mv " + started + ".tmp " + started + "\nexec sleep 60\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil { //nolint:gosec // G306: the test's own script has to be executable
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestKilledBuildLeavesNoSecret$") //nolint:gosec // G204: this test binary
	cmd.Env = append(os.Environ(), "HANREL_TEST_KILLED_BUILD="+work, "HANREL_TEST_REPO="+dir, "PATH="+bin+":"+os.Getenv("PATH"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if i > 300 {
			_ = cmd.Process.Kill()
			t.Fatal("the build never reached docker")
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	left := 0
	err := filepath.WalkDir(work, func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		left++
		b, err := os.ReadFile(p) //nolint:gosec // G304: the test's own TempDir
		if strings.Contains(string(b), secret) {
			t.Errorf("%s holds the secret in plain text", strings.TrimPrefix(p, work))
		}
		return err
	})
	if err != nil || left == 0 {
		t.Fatalf("%d files left, %v: the build was not killed halfway", left, err)
	}
	got, err := os.ReadFile(started) //nolint:gosec // G304: the test's own TempDir
	if err != nil {
		t.Fatal(err)
	}
	argv, env, _ := strings.Cut(string(got), "\n")
	if strings.Contains(argv, secret) || !strings.Contains(argv, "--secret id=GREETING,env=HANREL_SECRET_0") || !strings.Contains(env, "HANREL_SECRET_0="+secret+"\n") {
		t.Errorf("docker argv: %s", argv)
	}
}
