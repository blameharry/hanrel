package build

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDetectFunctions(t *testing.T) {
	const vite = `{"devDependencies":{"vite":"6"},"scripts":{"build":"vite build"}}`
	for name, c := range map[string]struct {
		files map[string]string
		want  Detected
	}{
		"api alone":              {map[string]string{"api/hello.js": ""}, Detected{Kind: KindFunctions}},
		"typescript, deep":       {map[string]string{"api/a/b/[id].ts": ""}, Detected{Kind: KindFunctions}},
		"static site":            {map[string]string{"api/hello.js": "", "index.html": ""}, Detected{Kind: KindFunctions}},
		"vite":                   {map[string]string{"api/hello.ts": "", "package.json": vite}, Detected{Kind: KindFunctions, PM: PMNpm, Build: true, HasBuildScript: true}},
		"dependencies only":      {map[string]string{"api/hello.ts": "", "package.json": `{"dependencies":{"zod":"4"},"main":"index.js"}`, "pnpm-lock.yaml": ""}, Detected{Kind: KindFunctions, PM: PMPnpm, Lockfile: true}},
		"a Dockerfile wins":      {map[string]string{"api/hello.js": "", "Dockerfile": "FROM scratch\n"}, Detected{Kind: KindDockerfile}},
		"next wins":              {map[string]string{"api/hello.js": "", "package.json": `{"dependencies":{"next":"16"}}`}, Detected{Kind: KindNext, PM: PMNpm}},
		"a server framework":     {map[string]string{"api/hello.js": "", "package.json": `{"dependencies":{"astro":"5"}}`}, Detected{Kind: KindRailpack, PM: PMNpm}},
		"an app that starts":     {map[string]string{"api/routes.js": "", "package.json": `{"scripts":{"start":"node app.js"}}`}, Detected{Kind: KindRailpack, PM: PMNpm}},
		"an app with a main":     {map[string]string{"api/routes.js": "", "src/app.js": "", "package.json": `{"main":"./src/app.js"}`}, Detected{Kind: KindRailpack, PM: PMNpm}},
		"an app with server.js":  {map[string]string{"api/routes.js": "", "server.js": "", "package.json": `{}`}, Detected{Kind: KindRailpack, PM: PMNpm}},
		"another language":       {map[string]string{"api/hello.js": "", "go.mod": "module x\n"}, Detected{Kind: KindRailpack}},
		"no function files":      {map[string]string{"api/_lib.js": "", "api/types.d.ts": "", "api/README.md": "", "api/node_modules/x/i.js": "", "index.html": ""}, Detected{Kind: KindStatic}},
		"a file called api":      {map[string]string{"api": "", "index.html": ""}, Detected{Kind: KindStatic}},
		"functions in elsewhere": {map[string]string{"src/api/hello.js": "", "index.html": ""}, Detected{Kind: KindStatic}},
	} {
		dir := t.TempDir()
		for f, body := range c.files {
			if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(f)), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, f), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := detect(dir, ""); err != nil || got != c.want {
			t.Errorf("%s: %+v %v, want %+v", name, got, err, c.want)
		}
	}
}

// A symlinked api/, or a symlink in it, leads out of the repo: neither counts.
func TestDetectFunctionsSymlinks(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "x.js"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	linked := writeFiles(t, map[string]string{"index.html": ""})
	if err := os.Symlink(outside, filepath.Join(linked, "api")); err != nil {
		t.Fatal(err)
	}
	inside := writeFiles(t, map[string]string{"index.html": ""})
	if err := os.Mkdir(filepath.Join(inside, "api"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "x.js"), filepath.Join(inside, "api", "x.js")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{linked, inside} {
		if got, err := detect(dir, ""); err != nil || got.Kind != KindStatic {
			t.Errorf("%+v %v", got, err)
		}
	}
}

func TestFunctionsTemplateRender(t *testing.T) {
	bare, err := renderDockerfile(Detected{Kind: KindFunctions}, "key", []string{"TOKEN"})
	if err != nil {
		t.Fatal(err)
	}
	if s := string(bare); strings.Contains(s, "npm") && strings.Contains(s, "npm install") || strings.Contains(s, "TOKEN") {
		t.Errorf("api/ alone installs or sees a secret:\n%s", s)
	}
	full, err := renderDockerfile(Detected{Kind: KindFunctions, PM: PMBun, Lockfile: true, Build: true, HasBuildScript: true}, "key", []string{"TOKEN"})
	if err != nil {
		t.Fatal(err)
	}
	s := string(full)
	if strings.Count(s, "id=TOKEN") != 1 || !strings.Contains(s, "bun install --frozen-lockfile") {
		t.Errorf("secret mounts or install:\n%s", s)
	}
	run := s[strings.LastIndex(s, "FROM "):]
	if !strings.Contains(run, "USER node") || strings.Contains(run, "RUN ") {
		t.Errorf("run stage:\n%s", run)
	}
	for _, sum := range esbuildSHA256 {
		if !strings.Contains(s, sum+" ;;") {
			t.Errorf("esbuild is not checked against %s", sum)
		}
	}
}

func TestRoute(t *testing.T) {
	for file, want := range map[string]string{
		"api/index.ts": "/api", "api/users/index.js": "/api/users", "api/users/[id].ts": "/api/users/[id]", "api/docs/[...path].mts": "/api/docs/[...path]", "api/v1.2/a.b.ts": "/api/v1.2/a.b",
	} {
		if got := Route(file); got != want {
			t.Errorf("%s = %s, want %s", file, got, want)
		}
	}
}

// The label lists what functions-build.mjs makes a route of, no more and no less.
func TestFunctionsLabel(t *testing.T) {
	files := map[string]string{}
	for _, f := range []string{
		"api/index.ts", "api/users/index.js", "api/users/[id].ts", "api/docs/[...path].mjs", "api/a.b.cts", "api/x.tsx",
		"api/_lib.js", "api/.hidden.js", "api/_dir/x.js", "api/node_modules/x/i.js", "api/types.d.ts", "api/types.d.mts", "api/a.test.ts", "api/a.spec.js", "api/README.md", "src/api/no.js",
	} {
		files[f] = "module.exports = () => {};"
	}
	dir := writeFiles(t, files)
	raw, ok := strings.CutPrefix(functionsLabel(filepath.Join(dir, "api")), FunctionsLabel+"=")
	var got Functions
	if err := json.Unmarshal([]byte(raw), &got); !ok || err != nil {
		t.Fatalf("%s %v", raw, err)
	}
	slices.Sort(got.Files)
	want := []string{"api/a.b.cts", "api/docs/[...path].mjs", "api/index.ts", "api/users/[id].ts", "api/users/index.js", "api/x.tsx"}
	if got.Total != len(want) || !slices.Equal(got.Files, want) {
		t.Fatalf("%+v, want %v", got, want)
	}

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node to compare with functions-build.mjs")
	}
	// The embedded copy: CI also runs this test's binary away from the source.
	script, err := templateFS.ReadFile("templates/functions-build.mjs")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(writeFiles(t, map[string]string{"build.mjs": string(script)}), "build.mjs")
	// "true" stands for esbuild: only the routes matter here.
	log, err := exec.Command(node, path, dir, t.TempDir(), "true").CombinedOutput() //nolint:gosec // a fixed script on the test's own files
	if err != nil {
		t.Fatalf("%v: %s", err, log)
	}
	for _, f := range want {
		if line := "hanrel:   " + Route(f) + " (" + strings.TrimSuffix(f, filepath.Ext(f)) + ")\n"; !strings.Contains(string(log), line) {
			t.Errorf("functions-build.mjs has no %q:\n%s", line, log)
		}
	}
	if !strings.Contains(string(log), "hanrel: 6 functions") {
		t.Errorf("functions-build.mjs counts others:\n%s", log)
	}
}

func TestFunctionsLabelBound(t *testing.T) {
	files := map[string]string{}
	for i := range 600 {
		files[fmt.Sprintf("api/%03d%s.js", i, strings.Repeat("\u00e9", 60))] = ""
	}
	raw := functionsLabel(filepath.Join(writeFiles(t, files), "api"))
	var got Functions
	if err := json.Unmarshal([]byte(strings.TrimPrefix(raw, FunctionsLabel+"=")), &got); err != nil || got.Total != 600 || len(got.Files) == 0 || len(got.Files) == 600 || len(raw)-len(FunctionsLabel+"=") > MaxFunctionsLabel {
		t.Fatalf("%d bytes, %d of %d files, %v", len(raw), len(got.Files), got.Total, err)
	}
}

func TestOnlyFunctionsGetTheLabel(t *testing.T) {
	src := writeFiles(t, map[string]string{"api/a.js": "", "index.html": ""})
	for kind, want := range map[Kind]bool{KindFunctions: true, KindStatic: false} {
		_, extra, err := writeGenerated(t.TempDir(), src, Detected{Kind: kind}, Request{CacheKey: "p_abc", SecretsHash: "ab"})
		if err != nil || slices.Contains(extra, "--label") != want {
			t.Errorf("%s: %q %v", kind, extra, err)
		}
	}
}
