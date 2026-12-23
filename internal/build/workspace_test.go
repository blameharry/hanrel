package build

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/validate"
)

func writeTree(t *testing.T, files map[string]string) string {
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

const nextPkg = `{"dependencies":{"next":"16.5.3"},"scripts":{"build":"next build"}}`

func TestInWorkspace(t *testing.T) {
	for name, tc := range map[string]struct {
		files       map[string]string
		rootDir     string
		src, appDir string // src relative to the repo
		pm          PM
		lock        bool
	}{
		"pnpm":                          {map[string]string{"pnpm-workspace.yaml": "packages: ['apps/*']", "pnpm-lock.yaml": "", "package.json": "{}", "apps/web/package.json": nextPkg}, "apps/web", ".", "apps/web", PMPnpm, true},
		"npm workspaces below the root": {map[string]string{"js/package.json": `{"workspaces":["apps/*"]}`, "js/package-lock.json": "{}", "js/apps/web/package.json": nextPkg}, "js/apps/web", "js", "apps/web", PMNpm, true},
		"packageManager of the root":    {map[string]string{"package.json": `{"workspaces":{"packages":["web"]},"packageManager":"yarn@4.1.0"}`, "web/package.json": nextPkg}, "web", ".", "web", PMYarnBerry, false},
		"not a member":                  {map[string]string{"pnpm-workspace.yaml": "packages: ['packages/*']", "pnpm-lock.yaml": "", "examples/demo/package.json": nextPkg}, "examples/demo", "examples/demo", "", PMNpm, false},
		"member of the outer workspace": {map[string]string{"package.json": `{"workspaces":["js/**"]}`, "package-lock.json": "{}", "js/pnpm-workspace.yaml": "onlyBuiltDependencies: [x]", "js/web/package.json": nextPkg}, "js/web", ".", "js/web", PMNpm, true},
		"own lockfile":                  {map[string]string{"pnpm-workspace.yaml": "packages: [web]", "web/package.json": nextPkg, "web/package-lock.json": "{}"}, "web", "web", "", PMNpm, true},
		"no workspace":                  {map[string]string{"package.json": "{}", "package-lock.json": "{}", "web/package.json": nextPkg}, "web", "web", "", PMNpm, false},
	} {
		t.Run(name, func(t *testing.T) {
			repo := writeTree(t, tc.files)
			src := filepath.Join(repo, tc.rootDir)
			d, err := Detect(src)
			if err != nil {
				t.Fatal(err)
			}
			got, d, err := inWorkspace(repo, src, tc.rootDir, d)
			if err != nil {
				t.Fatal(err)
			}
			if got != filepath.Join(repo, tc.src) || d.AppDir != tc.appDir || d.PM != tc.pm || d.Lockfile != tc.lock || d.Kind != KindNext || !d.HasBuildScript {
				t.Fatalf("src %s, %+v", got, d)
			}
		})
	}
}

// The repo is attacker controlled: a link must never lead to the host's files.
func TestWorkspaceSymlinks(t *testing.T) {
	secret := filepath.Join(writeTree(t, map[string]string{"s": "host secret"}), "s")
	repo := writeTree(t, map[string]string{"pnpm-workspace.yaml": "packages: ['apps/*']", "apps/web/package.json": nextPkg, "fixtures/big/package.json": strings.Repeat(" ", maxManifest+1), ".yarn/cache/x.zip": "z", "apps/web/src/package.json": "{}", "patches/a.patch": "p", "apps/web/index.js": "", "node_modules/x/package.json": "{}"})
	for _, l := range []string{"package.json", "apps/.npmrc", "patches/b.patch"} {
		if err := os.Symlink(secret, filepath.Join(repo, l)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Dir(secret), filepath.Join(repo, "linked")); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := copyManifests(repo, dst); err != nil {
		t.Fatal(err)
	}
	var got []string
	_ = filepath.WalkDir(dst, func(p string, e os.DirEntry, _ error) error {
		if !e.IsDir() {
			rel, _ := filepath.Rel(dst, p)
			got = append(got, filepath.ToSlash(rel))
		}
		return nil
	})
	if want := []string{"apps/web/package.json", "apps/web/src/package.json", "patches/a.patch", "pnpm-workspace.yaml"}; !slices.Equal(got, want) {
		t.Fatalf("copied %v, want %v", got, want)
	}
	if err := os.Symlink(secret, filepath.Join(repo, ".dockerignore")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := inWorkspace(repo, filepath.Join(repo, "apps/web"), "apps/web", Detected{Kind: KindNext}); !errors.Is(err, validate.ErrInvalid) {
		t.Fatalf("a linked .dockerignore: %v", err)
	}
}

func TestNextWorkspaceRender(t *testing.T) {
	d := Detected{Kind: KindNext, PM: PMPnpm, Lockfile: true, AppDir: "apps/web"}
	b, err := renderDockerfile(d, "p_abc", nil)
	if err != nil {
		t.Fatal(err)
	}
	df := string(b)
	for _, want := range []string{
		"COPY --from=hanrel manifests/ ./\n", "COPY --from=deps /app ./\n", "\nWORKDIR /app/apps/web\n", "target=/app/apps/web/.next/cache,",
		"COPY --from=build --chown=node:node /app/apps/web/.next/standalone ./\n", "/app/apps/web/.next/static ./apps/web/.next/static\n",
		"/app/apps/web/public ./apps/web/public\n", "/app/apps/web/.hanrel ./apps/web/.hanrel\nWORKDIR /app/apps/web\n", "next-sharp.mjs /app/apps/web\n",
	} {
		if !strings.Contains(df, want) {
			t.Errorf("lacks %q:\n%s", want, df)
		}
	}
	if strings.Contains(df, "COPY package.json") {
		t.Error("copies the root's package files only")
	}
	d.AppDir = "apps/web\nRUN x"
	if _, err := renderDockerfile(d, "p_abc", nil); !errors.Is(err, validate.ErrInvalid) {
		t.Fatalf("an app dir that breaks out of its line: %v", err)
	}
}

func TestIsMember(t *testing.T) {
	for _, tc := range []struct {
		globs string
		dir   string
		want  bool
	}{
		{"apps/*", "apps/web", true}, {"apps/*", "apps/a/web", false}, {"apps/**", "apps/a/web", true}, {"**", "a/b", true},
		{"./web/", "web", true}, {"web", "webx", false}, {"a.b", "axb", false}, {"packages/*", "examples/demo", false},
		{"apps/* !apps/old", "apps/old", false}, {"!apps/web apps/*", "apps/web", true}, {"{apps,libs}/*", "apps/web", true}, {"", "apps/web", false},
	} {
		if got := isMember(strings.Fields(tc.globs), tc.dir); got != tc.want {
			t.Errorf("%q names %s: %v, want %v", tc.globs, tc.dir, got, tc.want)
		}
	}
}

// The patterns come from the repo and are matched in hanrel's own process: no
// file may crash it or keep it busy.
func TestWorkspaceHostilePatterns(t *testing.T) {
	many := func(n int, s string) string { return "packages:\n" + strings.Repeat("  - "+s+"\n", n) }
	for name, tc := range map[string]struct {
		file string
		bad  bool // refused, rather than just no match
	}{
		"not UTF-8":           {"packages:\n  - !!binary \"/w==\"\n", true},
		"long":                {many(1, `"`+strings.Repeat("**/", 13_000)+`x"`), true},
		"many":                {many(1001, "x"), true},
		"worst within limits": {many(1000, `"`+strings.Repeat("**/*/", 39)+`x"`), false},
		"stars":               {many(1000, `"`+strings.Repeat("*a", 99)+`"`), false},
		"bad class":           {many(1, `'a\'`), false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := strings.TrimSuffix(strings.Repeat("a/", 100), "/")
			repo := writeTree(t, map[string]string{"pnpm-workspace.yaml": tc.file, dir + "/package.json": nextPkg})
			start := time.Now()
			_, ok, err := workspaceOf(repo, dir)
			if ok || errors.Is(err, validate.ErrInvalid) != tc.bad || (err != nil) != tc.bad {
				t.Errorf("member %v, error %v", ok, err)
			}
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("took %v", took)
			}
		})
	}
	list := writeTree(t, map[string]string{"package.json": `{"workspaces":["` + strings.Repeat("a", 201) + `"]}`, "web/package.json": nextPkg})
	if _, _, err := workspaceOf(list, "web"); !errors.Is(err, validate.ErrInvalid) {
		t.Errorf("a long pattern in package.json: %v", err)
	}
}
