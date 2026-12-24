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
		"the root of a workspace":       {map[string]string{"package.json": `{"workspaces":["lib"],` + nextPkg[1:], "package-lock.json": "{}", "lib/package.json": "{}"}, "", ".", "", PMNpm, true},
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
			if got != filepath.Join(repo, tc.src) || d.AppDir != tc.appDir || d.PM != tc.pm || d.Lockfile != tc.lock || d.Kind != KindNext || !d.HasBuildScript || d.Workspace != (tc.appDir != "" || tc.rootDir == "") {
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
	if _, _, err := inWorkspace(repo, filepath.Join(repo, "apps/web"), "apps/web", Detected{Kind: KindNext, PM: PMPnpm}); !errors.Is(err, validate.ErrInvalid) {
		t.Fatalf("a linked .dockerignore: %v", err)
	}
}

func TestNextWorkspaceRender(t *testing.T) {
	d := Detected{Kind: KindNext, PM: PMPnpm, Lockfile: true, Workspace: true, AppDir: "apps/web"}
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

// No install may ask the public registry for a name of the repo's own packages:
// whoever registers it there would get code into the build. A package of a
// workspace builds from the workspace, whatever builds it, or not at all.
func TestOwnPackagesStayOffTheRegistry(t *testing.T) {
	const (
		root   = `{"private":true,"workspaces":["apps/*","lib"]}`
		vite   = `{"scripts":{"build":"vite build"},"dependencies":{"@acme/lib":"*"},"devDependencies":{"vite":"8.4.6"}}`
		fn     = `{"dependencies":{"@acme/lib":"*"}}`
		server = `{"scripts":{"start":"node s.js"},"dependencies":{"@acme/lib":"*"}}`
	)
	app := func(pkg string, more map[string]string) map[string]string {
		files := map[string]string{"package.json": root, "package-lock.json": "{}", "lib/package.json": `{"name":"@acme/lib"}`, "apps/x/package.json": pkg}
		for k, v := range more {
			files[k] = v
		}
		return files
	}
	own := map[string]string{"apps/x/package-lock.json": "{}"}
	outside := func(lib, pkg string) map[string]string {
		return map[string]string{"package.json": `{"workspaces":["lib"]}`, "lib/package.json": lib, "apps/x/package.json": pkg}
	}
	for name, tc := range map[string]struct {
		files map[string]string
		kind  Kind
		src   string
		err   string // "" builds from src
	}{
		"static":                        {app(vite, nil), KindStatic, ".", ""},
		"functions":                     {app(fn, map[string]string{"apps/x/api/a.js": ""}), KindFunctions, ".", ""},
		"next":                          {app(nextPkg, nil), KindNext, ".", ""},
		"railpack":                      {app(server, nil), KindRailpack, "", "Railpack"},
		"railpack, public packages":     {app(`{"scripts":{"start":"x"}}`, nil), KindRailpack, "", "Railpack"},
		"railpack, own lockfile":        {app(server, own), KindRailpack, "", "@acme/lib"},
		"own lockfile":                  {app(vite, own), KindStatic, "", "@acme/lib"},
		"own lockfile, alias":           {app(`{"scripts":{"build":"x"},"optionalDependencies":{"vite":"1","l":"npm:@acme/lib@1"},"devDependencies":{"vite":"1"}}`, own), KindStatic, "", "@acme/lib"},
		"own lockfile, a path":          {app(strings.Replace(vite, `"*"`, `"file:./lib"`, 1), own), KindStatic, "apps/x", ""},
		"own lockfile, public packages": {app(strings.Replace(vite, "@acme/lib", "react", 1), own), KindStatic, "apps/x", ""},
		"not a member, private package": {outside(`{"name":"@acme/lib","private":true}`, vite), KindStatic, "", "@acme/lib"},
		"not a member, published":       {outside(`{"name":"@acme/lib"}`, vite), KindStatic, "apps/x", ""},
		"not a member, railpack":        {outside(`{"name":"other","private":true}`, server), KindRailpack, "apps/x", ""},
		"another language in a member":  {map[string]string{"package.json": root, "apps/x/go.mod": ""}, KindRailpack, "apps/x", ""},
	} {
		t.Run(name, func(t *testing.T) {
			repo := writeTree(t, tc.files)
			src := filepath.Join(repo, "apps/x")
			d, err := detect(src, "")
			if err != nil || d.Kind != tc.kind {
				t.Fatalf("detected %+v, %v", d, err)
			}
			got, d, err := inWorkspace(repo, src, "apps/x", d)
			if tc.err != "" {
				if !errors.Is(err, validate.ErrInvalid) || !strings.Contains(err.Error(), tc.err) || !strings.Contains(err.Error(), "apps/x") {
					t.Fatalf("%s, %+v, error %v", got, d, err)
				}
				return
			}
			if err != nil || got != filepath.Join(repo, tc.src) || d.Workspace != (tc.src == ".") {
				t.Fatalf("%s, %+v, error %v", got, d, err)
			}
		})
	}
}

func TestStaticAndFunctionsWorkspaceRender(t *testing.T) {
	// Without a lockfile pnpm would ask the registry for the workspace's packages.
	b, err := renderDockerfile(Detected{Kind: KindStatic, PM: PMPnpm, Workspace: true, Build: true, HasBuildScript: true}, "p_abc", nil)
	if err != nil || !strings.Contains(string(b), "pnpm install --link-workspace-packages\n") {
		t.Errorf("%v\n%s", err, b)
	}
	for _, tc := range []struct {
		d    Detected
		want []string
	}{
		{Detected{Kind: KindStatic, PM: PMNpm, Workspace: true, Build: true, HasBuildScript: true, Publish: "web/dist"}, []string{`"/app/web/dist"`}},
		{Detected{Kind: KindStatic, PM: PMNpm, Workspace: true, AppDir: "apps/x", Build: true, HasBuildScript: true, Publish: "dist"}, []string{"COPY . .\nWORKDIR /app/apps/x\n", `"/app/apps/x/dist"`}},
		{Detected{Kind: KindFunctions, PM: PMNpm, Workspace: true, Build: true, HasBuildScript: true}, []string{`"/app", "/hanrel/out"`}},
		{Detected{Kind: KindFunctions, PM: PMNpm, Workspace: true, AppDir: "apps/x", Build: true, HasBuildScript: true}, []string{"COPY . .\nWORKDIR /app/apps/x\n", `"/hanrel/functions-build.mjs", "/app/apps/x", "/hanrel/out"`, "\nWORKDIR /app/apps/x\nUSER node\n", `"/hanrel/functions.mjs","/app/apps/x","/hanrel/out"`}},
		{Detected{Kind: KindNext, PM: PMNpm, Workspace: true, HasBuildScript: true}, []string{"COPY --from=deps /app ./\n", "target=/app/.next/cache,"}},
	} {
		b, err := renderDockerfile(tc.d, "p_abc", nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range append(tc.want, "COPY --from=hanrel manifests/ ./\n") {
			if !strings.Contains(string(b), want) {
				t.Errorf("%+v lacks %q:\n%s", tc.d, want, b)
			}
		}
		if strings.Contains(string(b), "COPY package.json") {
			t.Errorf("%+v copies the root's package files only", tc.d)
		}
	}
}
