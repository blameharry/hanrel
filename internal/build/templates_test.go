package build

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// stages splits a Dockerfile into its stages, each starting at a FROM line.
func stages(df string) []string {
	var out []string
	for _, line := range strings.Split(df, "\n") {
		if strings.HasPrefix(line, "FROM ") || len(out) == 0 {
			out = append(out, "")
		}
		out[len(out)-1] += line + "\n"
	}
	return out
}

// runs joins backslash continued lines and returns every RUN instruction.
func runs(df string) []string {
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(df, "\\\n", " "), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "RUN ") {
			out = append(out, l)
		}
	}
	return out
}

func TestNextTemplateRender(t *testing.T) {
	const key = "p_abc"
	cacheID := regexp.MustCompile(`type=cache,id=([^,\s]+)`)
	for _, pm := range []PM{PMNpm, PMPnpm, PMYarn, PMYarnBerry, PMBun} {
		t.Run(string(pm), func(t *testing.T) {
			b, err := renderDockerfile(Detected{Kind: KindNext, PM: pm, Lockfile: true, HasBuildScript: true}, key, []string{"A", "B"})
			if err != nil {
				t.Fatal(err)
			}
			df := string(b)
			froms := 0
			for _, l := range strings.Split(df, "\n") {
				if f, ok := strings.CutPrefix(l, "FROM "); ok {
					froms++
					if img, _, _ := strings.Cut(f, " "); img != nodeImage {
						t.Errorf("FROM %s, want %s", img, nodeImage)
					}
				}
			}
			if froms != 3 {
				t.Errorf("%d FROM lines, want 3", froms)
			}
			ids := cacheID.FindAllStringSubmatch(df, -1)
			if len(ids) == 0 {
				t.Fatal("no cache mounts")
			}
			for _, m := range ids {
				if !strings.HasPrefix(m[1], key+"-") {
					t.Errorf("cache id %q lacks the %q prefix", m[1], key+"-")
				}
			}
			if strings.Count(df, "type=cache") != len(ids) {
				t.Error("a cache mount has no id")
			}
			if !regexp.MustCompile(`id=` + key + `-next,target=/app/\.next/cache,sharing=locked`).MatchString(df) {
				t.Error(".next/cache mount is not sharing=locked")
			}
			if n := strings.Count(df, "--mount=type=secret"); n != 2 {
				t.Errorf("%d secret mounts, want 2", n)
			}
			var build, install string
			for _, r := range runs(df) {
				switch {
				case strings.Contains(r, "type=secret"):
					if build != "" {
						t.Errorf("secrets on more than one RUN:\n%s\n%s", build, r)
					}
					build = r
				case strings.Contains(r, "id="+key+"-"+string(pm)+","):
					install = r
				}
			}
			if !strings.Contains(build, "id=A,env=A") || !strings.Contains(build, "id=B,env=B") || !strings.Contains(build, "build") {
				t.Errorf("secret mounts not on the build RUN: %q", build)
			}
			if install == "" || strings.Contains(install, "type=secret") {
				t.Errorf("install RUN missing or has a secret mount: %q", install)
			}
			st := stages(df)
			last := st[len(st)-1]
			if !strings.Contains(last, "\nUSER node\n") || strings.Contains(last, "ARG ") || strings.Contains(last, "secret") {
				t.Errorf("run stage must have USER node and no ARG or secret:\n%s", last)
			}
		})
	}
	b, err := renderDockerfile(Detected{Kind: KindNext, PM: PMNpm}, key, nil)
	if err != nil {
		t.Fatal(err)
	}
	if df := string(b); !strings.Contains(df, "npm install") || strings.Contains(df, "npm ci") || strings.Contains(df, "type=secret") {
		t.Errorf("lockless npm render:\n%s", df)
	}
	if !strings.Contains(string(b), "node node_modules/next/dist/bin/next build") {
		t.Error("no build script should run next build directly")
	}
	// BuildKit's layer cache key ignores cache mount ids, so the project must
	// be in every node stage's ENV: otherwise two projects with identical
	// package files share (and can poison) one node_modules layer.
	other, err := renderDockerfile(Detected{Kind: KindNext, PM: PMNpm}, "p_other", nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, st := range [][]string{stages(string(b)), stages(string(other))} {
		k := []string{key, "p_other"}[i]
		for _, s := range st[1:3] { // deps and build
			if !strings.Contains(s, "ENV HANREL_CACHE_KEY="+k+" ") {
				t.Errorf("stage lacks ENV HANREL_CACHE_KEY=%s:\n%s", k, s)
			}
		}
		if strings.Contains(st[3], "HANREL_CACHE_KEY") {
			t.Errorf("run stage carries HANREL_CACHE_KEY:\n%s", st[3])
		}
	}
}

func TestRenderRejectsBadInput(t *testing.T) {
	d := Detected{Kind: KindNext, PM: PMNpm, Lockfile: true}
	if _, err := renderDockerfile(d, "p_ok", []string{"A-B"}); err == nil {
		t.Error("key A-B accepted")
	}
	if _, err := renderDockerfile(d, "x y", nil); err == nil {
		t.Error("cache key x y accepted")
	}
	if _, err := renderDockerfile(Detected{Kind: KindNext, PM: "evil; rm"}, "p_ok", nil); err == nil {
		t.Error("unknown PM accepted")
	}
}

func TestWriteGenerated(t *testing.T) {
	work, src := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(src, ".dockerignore"), []byte("secret.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := Request{CacheKey: "p_abc", SecretsHash: "abc123", Env: map[string]string{"B": "2", "A": "1"}}
	df, extra, err := writeGenerated(work, src, Detected{Kind: KindNext, PM: PMNpm, Lockfile: true}, r)
	if err != nil {
		t.Fatal(err)
	}
	if df != filepath.Join(work, "Dockerfile") {
		t.Errorf("dockerfile %s", df)
	}
	ign, err := os.ReadFile(filepath.Join(work, "Dockerfile.dockerignore")) //nolint:gosec // G304: t.TempDir path.
	if err != nil {
		t.Fatal(err)
	}
	if string(ign) != ".git\nnode_modules\n.next\nsecret.txt\n" {
		t.Errorf("dockerignore %q", ign)
	}
	if _, err := os.Stat(filepath.Join(work, "hanrel", "wrap-next.mjs")); err != nil {
		t.Error(err)
	}
	want := []string{"--build-context", "hanrel=" + filepath.Join(work, "hanrel"), "--build-arg", "HANREL_SECRETS_HASH=abc123"}
	if strings.Join(extra, " ") != strings.Join(want, " ") {
		t.Errorf("extra %q, want %q", extra, want)
	}
	for _, h := range []string{"not hex", ""} {
		if _, _, err := writeGenerated(t.TempDir(), src, Detected{Kind: KindNext, PM: PMNpm}, Request{CacheKey: "p_abc", SecretsHash: h}); err == nil {
			t.Errorf("secrets hash %q accepted", h)
		}
	}
	// A symlinked .dockerignore is skipped, not followed.
	src2 := t.TempDir()
	if err := os.Symlink("/etc/passwd", filepath.Join(src2, ".dockerignore")); err != nil {
		t.Fatal(err)
	}
	work2 := t.TempDir()
	if _, _, err := writeGenerated(work2, src2, Detected{Kind: KindNext, PM: PMNpm}, Request{CacheKey: "p_abc", SecretsHash: "ab"}); err != nil {
		t.Fatal(err)
	}
	ign2, _ := os.ReadFile(filepath.Join(work2, "Dockerfile.dockerignore")) //nolint:gosec // G304: t.TempDir path.
	if string(ign2) != ".git\nnode_modules\n.next\n" {
		t.Errorf("symlinked dockerignore was read: %q", ign2)
	}
}

func TestWriteGeneratedOversizedDockerignore(t *testing.T) {
	src, work := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(src, ".dockerignore"), []byte(strings.Repeat("x\n", maxDockerignore)), 0o600); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	if _, _, err := writeGenerated(work, src, Detected{Kind: KindNext, PM: PMNpm}, Request{CacheKey: "p_abc", SecretsHash: "ab", Log: &log}); err != nil {
		t.Fatal(err)
	}
	ign, _ := os.ReadFile(filepath.Join(work, "Dockerfile.dockerignore")) //nolint:gosec // G304: t.TempDir path.
	if string(ign) != ".git\nnode_modules\n.next\n" {
		t.Errorf("oversized dockerignore was used: %d bytes", len(ign))
	}
	if !strings.Contains(log.String(), "hanrel: ignoring .dockerignore") {
		t.Errorf("no log line for the dropped .dockerignore: %q", log.String())
	}
}
