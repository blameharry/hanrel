package build

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	d.Source = true
	if b, err := renderDockerfile(d, "p_abc", nil); err != nil || !strings.Contains(string(b), "manifests/ ./\n# One of them has a script that the install runs, such as prepare: tsc.\nCOPY . .\nRUN ") {
		t.Errorf("no source for the install scripts: %v\n%s", err, b)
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
		{"{apps,libs}/*", "tools/web", false}, {"{a,b}/{c,d}", "b/c", true}, {"[ab]/x", "b/x", true}, {"[ab]/x", "c/x", false},
	} {
		list, _ := json.Marshal(strings.Fields(tc.globs))
		w, err := readWorkspace(writeTree(t, map[string]string{"package.json": `{"workspaces":` + string(list) + `}`}), ".")
		if err != nil {
			t.Fatal(err)
		}
		left := maxMatching
		if got, err := w.has(tc.dir, &left); got != tc.want || err != nil {
			t.Errorf("%q names %s: %v, want %v; %v", tc.globs, tc.dir, got, tc.want, err)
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
		"many braces":         {many(1, `"`+strings.Repeat("{a,b}", 30)+`"`), true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := strings.TrimSuffix(strings.Repeat("a/", 100), "/")
			repo := writeTree(t, map[string]string{"pnpm-lock.yaml": "", "pnpm-workspace.yaml": tc.file, dir + "/package.json": nextPkg})
			start := time.Now()
			_, d, err := inWorkspace(repo, filepath.Join(repo, dir), dir, Detected{Kind: KindNext, PM: PMNpm})
			if d.Workspace || errors.Is(err, validate.ErrInvalid) != tc.bad || (err != nil) != tc.bad {
				t.Errorf("%+v, error %v", d, err)
			}
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("took %v", took)
			}
		})
	}
	list := writeTree(t, map[string]string{"package.json": `{"workspaces":["` + strings.Repeat("a", 201) + `"]}`, "web/package.json": nextPkg})
	if _, err := readWorkspace(list, "."); !errors.Is(err, validate.ErrInvalid) {
		t.Errorf("a long pattern in package.json: %v", err)
	}
}

// An install that needs a package of the repo itself has a lockfile that covers
// it, or is refused: the public registry may have another one of that name.
func TestOwnPackagesNeedALockfile(t *testing.T) {
	const (
		root   = `{"private":true,"workspaces":["apps/*","lib"]}`
		lib    = `{"name":"@acme/lib","version":"1.2.0"}`
		vite   = `{"scripts":{"build":"vite build"},"dependencies":{"@acme/lib":"*"},"devDependencies":{"vite":"8.4.6"}}`
		public = `{"scripts":{"build":"vite build"},"devDependencies":{"vite":"8.4.6"}}`
		alone  = `{"scripts":{"start":"node s.js"},"dependencies":{"@corp/secret":"*"}}`
		fn     = `{"dependencies":{"@acme/lib":"*"}}`
		server = `{"scripts":{"start":"node s.js"},"dependencies":{"@acme/lib":"*"}}`
		lock   = `{"packages":{"node_modules/@acme/lib":{"resolved":"lib","link":true}}}`
	)
	type files map[string]string
	app := func(pkg string, more files) files {
		f := files{"package.json": root, "package-lock.json": lock, "lib/package.json": lib, "apps/x/package.json": pkg}
		for k, v := range more {
			if f[k] = v; v == "-" {
				delete(f, k)
			}
		}
		return f
	}
	bom := "\ufeff"
	for name, tc := range map[string]struct {
		files files
		src   string // where it builds, "" if err
		err   string
	}{
		"static":                      {app(vite, nil), ".", ""},
		"functions":                   {app(fn, files{"apps/x/api/a.js": ""}), ".", ""},
		"next":                        {app(nextPkg, nil), ".", ""},
		"byte order marks":            {app(bom+vite, files{"package.json": bom + root, "lib/package.json": bom + lib}), ".", ""},
		"byte order mark, no lock":    {app(bom+vite, files{"package.json": bom + root, "package-lock.json": "-"}), "", `"@acme/lib"`},
		"no lockfile":                 {app(vite, files{"package-lock.json": "-"}), "", "Commit your lockfile"},
		"lockfile of another manager": {app(vite, files{"package-lock.json": "-", "bun.lock": lock, "package.json": `{"packageManager":"pnpm@10.0.0"}`, "pnpm-workspace.yaml": "packages: ['apps/*', lib]"}), "", "no lockfile of pnpm"},
		"no version":                  {app(vite, files{"lib/package.json": `{"name":"@acme/lib"}`, "package-lock.json": "-"}), "", `"@acme/lib"`},
		"workspace:, no lockfile":     {app(strings.Replace(vite, `"*"`, `"workspace:*"`, 1), files{"package-lock.json": "-"}), "", `"@acme/lib"`},
		"needs none, no lockfile":     {app(public, files{"package-lock.json": "-"}), ".", ""},
		"only another needs it":       {app(public, files{"package-lock.json": "-", "apps/y/package.json": fn}), "apps/x", ""},

		"through another package": {app(strings.Replace(vite, "@acme/lib", "ui", 1), files{"package-lock.json": "-", "apps/ui/package.json": `{"name":"ui","dependencies":{"@acme/lib":"*"}}`}), "", `apps/ui depends on "@acme/lib"`},
		"yarn 1":                  {app(vite, files{"package-lock.json": "-", "yarn.lock": ""}), ".", ""},
		"a member is YAML":        {app(vite, files{"lib/package.json": "-", "lib/package.yaml": "name: x"}), "", "package.json only"},

		// Each package manager has its own list of packages.
		"npm, with settings for pnpm":  {app(vite, files{"pnpm-workspace.yaml": "onlyBuiltDependencies: [x]"}), ".", ""},
		"npm, with a list for pnpm":    {app(vite, files{"package.json": `{"workspaces":["lib"]}`, "pnpm-workspace.yaml": "packages: ['apps/*', lib]"}), "apps/x", ""},
		"npm, with a bad pnpm file":    {app(vite, files{"pnpm-workspace.yaml": "a: b: c"}), ".", ""},
		"pnpm, with a list for others": {app(vite, files{"package-lock.json": "-", "pnpm-lock.yaml": "", "pnpm-workspace.yaml": "packages: [lib]"}), "apps/x", ""},
		"pnpm, nothing else says so":   {app(vite, files{"package-lock.json": "-", "package.json": "{}", "pnpm-workspace.yaml": "packages: ['apps/*', lib]"}), "", "no lockfile of pnpm"},
		"pnpm, its own list":           {app(vite, files{"package-lock.json": "-", "pnpm-lock.yaml": "", "package.json": "{}", "pnpm-workspace.yaml": "packages: ['apps/*', lib]"}), ".", ""},
		"pnpm, a bad file":             {app(vite, files{"package-lock.json": "-", "pnpm-lock.yaml": "", "pnpm-workspace.yaml": "a: b: c"}), "", "not valid YAML"},

		// Packages of a workspace are peers of each other without any harm, but
		// npm fetches the peers of one that is taken out.
		"peers":                  {app(public, files{"package-lock.json": "-", "apps/theme/package.json": `{"name":"theme","peerDependencies":{"@acme/lib":">=1"}}`}), ".", ""},
		"peers, with a lockfile": {app(vite, files{"package-lock.json": "-", "yarn.lock": "", "apps/theme/package.json": `{"name":"theme","peerDependencies":{"@acme/lib":">=1"}}`}), ".", ""},
		"peers, taken out":       {app(`{"scripts":{"start":"x"},"peerDependencies":{"@acme/lib":">=1"}}`, nil), "", `"@acme/lib"`},
		"directories, taken out": {app(`{"scripts":{"start":"x"},"dependencies":{"ui":"file:./ui"}}`, files{"apps/x/ui/package.json": `{"name":"ui","dependencies":{"@acme/lib":"*"}}`}), "", `apps/x/ui depends on "@acme/lib"`},
		"directories, unlocked":  {app(`{"scripts":{"build":"x"},"dependencies":{"ui":"file:./ui","vite":"8"}}`, files{"package-lock.json": "-", "apps/x/ui/package.json": `{"name":"ui","dependencies":{"@acme/lib":"*"}}`, "apps/y/package.json": fn}), "", "Commit your lockfile"},

		"its workspace's directories, taken out": {app(`{"scripts":{"start":"x"},"workspaces":["p"]}`, files{"apps/x/p/package.json": `{"name":"p","dependencies":{"ui":"file:../ui"}}`, "apps/x/ui/package.json": `{"name":"ui","dependencies":{"@acme/lib":"*"}}`}), "", `apps/x/ui depends on "@acme/lib"`},

		// Taken out, it would not see the registries of the workspace.
		"registry in .npmrc":          {app(alone, files{".npmrc": "@corp:registry=https://npm.corp.example\n"}), "", "whose .npmrc names a registry"},
		"registry in .yarnrc":         {app(alone, files{".yarnrc": `"@corp:registry" "https://npm.corp.example"`}), "", "whose .yarnrc names"},
		"registry in .yarnrc.yml":     {app(alone, files{".yarnrc.yml": "npmScopes: {corp: {npmRegistryServer: 'https://npm.corp.example'}}"}), "", "whose .yarnrc.yml names"},
		"registry in bunfig.toml":     {app(alone, files{"bunfig.toml": "[install.scopes]\ncorp = \"https://npm.corp.example\"\n"}), "", "whose bunfig.toml names"},
		"registry in pnpm's file":     {app(alone, files{"pnpm-workspace.yaml": "registries:\n  '@corp': https://npm.corp.example\n"}), "", "whose pnpm-workspace.yaml names"},
		"registry, no lockfile":       {app(public, files{"package-lock.json": "-", "apps/y/package.json": fn, ".npmrc": "registry=https://npm.corp.example"}), "", "whose .npmrc names a registry"},
		"registry, the app's own too": {app(alone, files{".npmrc": "registry=https://npm.corp.example", "apps/x/.npmrc": "registry=https://npm.corp.example"}), "apps/x", ""},
		"a token for npm":             {app(alone, files{".npmrc": "//registry.npmjs.org/:_authToken=${NPM_TOKEN}"}), "apps/x", ""},
		"other settings":              {app(alone, files{".npmrc": "engine-strict=true"}), "apps/x", ""},
		"registry, in the workspace":  {app(vite, files{".npmrc": "registry=https://npm.corp.example"}), ".", ""},

		// Nothing is taken out of a workspace here: it is the user's own install.
		"not a member":               {app(vite, files{"package.json": `{"workspaces":["lib"]}`}), "apps/x", ""},
		"not in the braces":          {app(vite, files{"package.json": `{"workspaces":["{libs,lib}"]}`}), "apps/x", ""},
		"a fixture has a dep's name": {app(public, files{"package-lock.json": "-", "test/vite/package.json": `{"name":"vite"}`}), ".", ""},
		"its own workspace":          {app(`{"workspaces":["a","b"],"scripts":{"build":"x"},"dependencies":{"vite":"1"}}`, files{"package.json": "{}", "apps/x/b/package.json": lib, "apps/x/a/package.json": fn}), "", `apps/x/a depends on "@acme/lib"`},

		"railpack, member":            {app(server, nil), "", "set rootDir to the workspace's directory"},
		"railpack, public packages":   {app(`{"scripts":{"start":"x"},"dependencies":{"express":"5"}}`, nil), "apps/x", ""},
		"railpack, python with tools": {app(`{"devDependencies":{"prettier":"3"}}`, files{"apps/x/main.py": "", "apps/x/requirements.txt": ""}), "apps/x", ""},

		"own lockfile, a path":          {app(strings.Replace(vite, `"*"`, `"file:./lib"`, 1), files{"apps/x/package-lock.json": "{}"}), "apps/x", ""},
		"own lockfile, public packages": {app(public, files{"apps/x/package-lock.json": "{}"}), "apps/x", ""},
		"in the braces":                 {app(vite, files{"package.json": `{"workspaces":["{lib,apps/*}"]}`}), ".", ""},

		"a member is not JSON":   {app(vite, files{"lib/package.json": "{"}), "", "lib: hanrel cannot tell"},
		"a fixture is not JSON":  {app(vite, files{"lib/test/package.json": "{"}), ".", ""},
		"the root is not JSON":   {app(vite, files{"package.json": "{"}), "", "not valid JSON"},
		"odd workspaces":         {app(vite, files{"package.json": `{"workspaces":"apps"}`}), "", "workspaces must be"},
		"unknown pattern syntax": {app(vite, files{"package.json": `{"workspaces":["apps/!(y)"]}`}), "", "syntax"},
	} {
		t.Run(name, func(t *testing.T) {
			repo := writeTree(t, tc.files)
			src := filepath.Join(repo, "apps/x")
			d, err := detect(src, "")
			if err != nil {
				t.Fatal(err)
			}
			got, d, err := inWorkspace(repo, src, "apps/x", d)
			if tc.err != "" {
				if !errors.Is(err, validate.ErrInvalid) || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("%s, %+v, error %v", got, d, err)
				}
				return
			}
			if err != nil || got != filepath.Join(repo, tc.src) || d.Workspace != (tc.src == ".") || d.LeftWorkspace != (name == "only another needs it") {
				t.Fatalf("%s, %+v, error %v", got, d, err)
			}
		})
	}
}

// What decides who is a member, and the members themselves, are never links.
func TestWorkspaceLinks(t *testing.T) {
	for link, bad := range map[string]bool{"lib": true, "pnpm-workspace.yaml": false, "apps/y": true, "apps/README.md": false, "apps/gone": false, "docs/y": false} {
		repo := writeTree(t, map[string]string{"package.json": `{"workspaces":["apps/*","lib"]}`, "package-lock.json": "{}", "real/package.json": "{}", "real/file": "", "apps/x/package.json": nextPkg, "docs/a": ""})
		to := map[string]string{"pnpm-workspace.yaml": "real/file", "apps/README.md": "real/file", "apps/gone": "nowhere"}[link]
		if to == "" {
			to = "real"
		}
		if err := os.Symlink(strings.Repeat("../", strings.Count(link, "/"))+to, filepath.Join(repo, link)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := inWorkspace(repo, filepath.Join(repo, "apps/x"), "apps/x", Detected{Kind: KindNext, PM: PMNpm}); errors.Is(err, validate.ErrInvalid) != bad || (err != nil) != bad {
			t.Errorf("a linked %s: %v", link, err)
		}
	}
}

// More fixtures than a workspace may have packages do not matter to an app that
// needs none of them.
func TestManyFixtures(t *testing.T) {
	files := map[string]string{"apps/x/package.json": nextPkg, "apps/x/package-lock.json": "{}"}
	for i := range maxManifests + 1 {
		files["test/f"+strconv.Itoa(i)+"/package.json"] = "{}"
	}
	repo := writeTree(t, files)
	if _, _, err := inWorkspace(repo, filepath.Join(repo, "apps/x"), "apps/x", Detected{Kind: KindNext, PM: PMNpm, Lockfile: true}); err != nil {
		t.Error(err)
	}
}

func TestStaticAndFunctionsWorkspaceRender(t *testing.T) {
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

// repoPackages does not look into these, and a rootDir can name them.
func TestAppInSkippedDirectory(t *testing.T) {
	for _, dir := range []string{"node_modules/foo", "a/.next/foo", ".git/foo"} {
		repo := writeTree(t, map[string]string{"package.json": `{"workspaces":["**"]}`, dir + "/package.json": `{"scripts":{"start":"x","build":"x"}}`, dir + "/package-lock.json": "{}"})
		for _, static := range []bool{false, true} {
			_, err := (&Builder{WorkDir: t.TempDir()}).Build(t.Context(), Request{Dir: repo, RootDir: dir, Static: static, ImageTag: "hanrel/x:d1", CacheKey: "k", SecretsHash: "ab"})
			if !errors.Is(err, validate.ErrInvalid) || !strings.Contains(err.Error(), dir) {
				t.Errorf("%s: %v", dir, err)
			}
		}
	}
}

// bun reads its registries from bunfig.toml.
func TestInstallSeesBunfig(t *testing.T) {
	b, err := renderDockerfile(Detected{Kind: KindStatic, PM: PMBun, Build: true, HasBuildScript: true}, "p_abc", nil)
	if err != nil || !strings.Contains(string(b), " bunfig.toml* ./\n") {
		t.Errorf("%v\n%s", err, b)
	}
	dst := t.TempDir()
	if err := copyManifests(writeTree(t, map[string]string{"bunfig.toml": "x"}), dst); err != nil || !isRegular(dst, "bunfig.toml") {
		t.Errorf("not among the workspace's manifests: %v", err)
	}
}

// git stores equal files once: a tiny repo can hold any number of them, and an
// out of memory kill would end the whole process.
func TestPackagesAreBounded(t *testing.T) {
	t.Parallel()
	var big strings.Builder
	big.WriteString(`{"name":"x","dependencies":{"a":""`)
	for i := 0; big.Len() < maxPackageJSON-50; i++ {
		big.WriteString(`,"` + strconv.FormatInt(int64(i), 16) + `":""`)
	}
	big.WriteString("}}")
	const all, none = `{"workspaces":["d*"]}`, `{"workspaces":["lib"]}`
	for name, tc := range map[string]struct {
		root, body string
		copies     int
		want       string // "" is allowed
	}{
		"large":                   {all, big.String(), maxPackageBytes/big.Len() + 1, "larger than 32 MB together"},
		"large but few":           {all, big.String(), 5, ""},
		"large, not of the app's": {none, big.String(), 100, ""},
		"many":                    {all, "{}", maxPackages + 1, "more than 20000 packages"},
		"many, not of the app's":  {none, "{}", maxPackages + 1, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := writeTree(t, map[string]string{"package.json": tc.root, "big": tc.body})
			for i := range tc.copies {
				dir := filepath.Join(repo, "d"+strconv.Itoa(i))
				if err := errors.Join(os.Mkdir(dir, 0o750), os.Link(filepath.Join(repo, "big"), filepath.Join(dir, "package.json"))); err != nil {
					t.Fatal(err)
				}
			}
			_, _, err := inWorkspace(repo, repo, "", Detected{Kind: KindStatic, PM: PMNpm})
			if tc.want == "" && err != nil || tc.want != "" && (!errors.Is(err, validate.ErrInvalid) || !strings.Contains(err.Error(), tc.want)) {
				t.Error(err)
			}
		})
	}
}

// Only links to packages are asked about: what is remembered of them is then
// bounded by the number of packages.
func TestDanglingLinksAreForgotten(t *testing.T) {
	repo := writeTree(t, map[string]string{"package.json": "{}", "real/package.json": "{}", "file": ""})
	for link, to := range map[string]string{"gone": "nowhere", "to-file": "file", "to-dir": ".", "linked": "real"} {
		if err := os.Symlink(to, filepath.Join(repo, link)); err != nil {
			t.Fatal(err)
		}
	}
	var asked []string
	pkgs, err := repoPackages(repo, func(dir string) (bool, error) {
		asked = append(asked, dir)
		return true, nil
	})
	if want := []string{"linked", ".", "real", "to-dir"}; err != nil || !slices.Equal(asked, want) || len(pkgs) != len(want) {
		t.Errorf("asked about %v, want %v; %d packages, %v", asked, want, len(pkgs), err)
	}
}
