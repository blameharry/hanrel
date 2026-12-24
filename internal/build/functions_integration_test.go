//go:build integration

package build_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/validate"
)

// The repo a Vercel user has: a built front end, TypeScript functions that
// import each other's code and types without extensions, a dependency.
func TestBuildFunctions(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"package.json":        `{"scripts":{"build":"mkdir -p dist && echo \"home $BUILD_SECRET\" | tr a-z A-Z > dist/index.html"},"dependencies":{"is-number":"7.0.0"}}`,
		"lib/greet.ts":        "export interface Who { name: string }\nexport const greet = (w: Who) => `hi ${w.name}`;",
		"api/hello.ts":        "import { VercelRequest, VercelResponse } from '@vercel/node';\nimport isNumber from 'is-number';\nexport default (req: VercelRequest, res: VercelResponse) => res.json({ n: isNumber(req.query.n), env: process.env.RUNTIME ?? null });",
		"api/users/[id].ts":   "import { greet, Who } from '../../lib/greet';\nexport function GET(request: Request) { const who: Who = { name: new URL(request.url).searchParams.get('id')! }; return new Response(greet(who)); }",
		"api/_private/key.js": "export default (req, res) => res.end('ESCAPED');",
		"private.js":          "export default (req, res) => res.end('ESCAPED');",
		".env":                "ESCAPED",
	} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run(t, dir, "git", "init", "-q", "-b", "main")
	commit(t, dir)
	img := tag(t)
	var log bytes.Buffer
	b := &build.Builder{AllowLocal: true}
	if _, err := b.Build(t.Context(), build.Request{RepoURL: dir, Ref: "main", ImageTag: img, CacheKey: "t-" + randHex(t), SecretsHash: randHex(t), Env: map[string]string{"BUILD_SECRET": "b1"}, Log: &log}); err != nil {
		t.Fatalf("Build: %v\n%s", err, log.String())
	}
	if !strings.Contains(log.String(), "hanrel: detected functions (npm)") || !strings.Contains(log.String(), "/api/users/[id]") {
		t.Errorf("build log:\n%s", log.String())
	}
	get := serveImage(t, img, "")
	for path, want := range map[string]string{
		"/":                     "HOME B1",
		"/client/route":         "HOME B1",
		"/api/hello?n=5":        `{"n":true,"env":null}`,
		"/api/users/ann":        "hi ann",
		"/api/nope":             "no such function",
		"/api/_private/key":     "no such function",
		"/api/..%2fprivate":     "malformed path",
		"/api/%2e%2e%2fprivate": "malformed path",
		"/.env":                 "HOME B1",
		"/private.js":           "HOME B1",
	} {
		if code, body := get(path); strings.TrimSpace(body) != want {
			t.Errorf("%s: %d %q, want %q", path, code, body, want)
		}
	}
	if l := run(t, "", "docker", "image", "inspect", "-f", `{{index .Config.Labels "hanrel.functions"}}`, img); strings.TrimSpace(l) != `{"total":2,"files":["api/hello.ts","api/users/[id].ts"]}` {
		t.Errorf("functions label: %q", l)
	}
	if u := run(t, "", "docker", "image", "inspect", "-f", "{{.Config.User}}", img); strings.TrimSpace(u) != "node" {
		t.Errorf("runs as %q", u)
	}
}

const workspaceLock = `{"lockfileVersion":3,"requires":true,"packages":{
"":{"workspaces":["lib","site","fn","bad"],"dependencies":{"@hanrel-test/lib":"*"}},
"lib":{"name":"@hanrel-test/lib","version":"1.0.0","dependencies":{"is-number":"7.0.0"}},
"site":{"dependencies":{"@hanrel-test/lib":"*"}},"fn":{"dependencies":{"@hanrel-test/lib":"*"}},"bad":{},
"node_modules/@hanrel-test/lib":{"resolved":"lib","link":true},"node_modules/site":{"resolved":"site","link":true},
"node_modules/fn":{"resolved":"fn","link":true},"node_modules/bad":{"resolved":"bad","link":true},
"node_modules/is-number":{"version":"7.0.0","resolved":"https://registry.npmjs.org/is-number/-/is-number-7.0.0.tgz","integrity":"sha512-41Cifkg6e8TylSpdtTpeLVMqvSBEVzTttHvERD741+pnZ8ANv0004MRL43QKPDlK9cGvNp6NZWZUBlbGXYxxng=="}}}`

// The packages of a workspace have dependencies of their own and use each
// other. @hanrel-test/lib is on no registry, and what it exports is made by its
// prepare script, during the install.
func TestBuildWorkspacePackages(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"package.json":      `{"private":true,"type":"module","workspaces":["lib","site","fn","bad"],"scripts":{"build":"npm run build -w site"},"dependencies":{"@hanrel-test/lib":"*"}}`,
		"api/root.js":       "import { five } from '@hanrel-test/lib';\nexport const GET = () => new Response('root ' + five);",
		"public/index.html": "root site",
		"lib/package.json":  `{"name":"@hanrel-test/lib","version":"1.0.0","type":"module","exports":"./dist/index.js","scripts":{"prepare":"mkdir -p dist && cp index.js dist/"},"dependencies":{"is-number":"7.0.0"}}`,
		"package-lock.json": workspaceLock,
		"lib/index.js":      "import isNumber from 'is-number';\nexport const five = isNumber(5) ? 'five' : '';",
		"site/package.json": `{"name":"site","private":true,"type":"module","scripts":{"build":"node build.js"},"dependencies":{"@hanrel-test/lib":"*"}}`,
		"site/build.js":     "import { mkdirSync, writeFileSync } from 'node:fs';\nimport { five } from '@hanrel-test/lib';\nmkdirSync('dist', { recursive: true });\nwriteFileSync('dist/index.html', 'site ' + five);",
		"fn/package.json":   `{"name":"fn","private":true,"type":"module","dependencies":{"@hanrel-test/lib":"*"}}`,
		"fn/api/lib.js":     "import { five } from '@hanrel-test/lib';\nexport const GET = () => new Response('fn ' + five);",
		"bad/package.json":  `{"name":"bad","private":true,"scripts":{"build":"no-such-tool build"}}`,
	} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run(t, dir, "git", "init", "-q", "-b", "main")
	commit(t, dir)
	b := &build.Builder{AllowLocal: true}
	key, hash := "t-"+randHex(t), randHex(t)
	for name, tc := range map[string]struct {
		req        build.Request
		path, want string
		fails      string
	}{
		"static, root":       {build.Request{Static: true, PublishDir: "site/dist"}, "/", "site five", ""},
		"static, package":    {build.Request{Static: true, RootDir: "site"}, "/", "site five", ""},
		"functions, root":    {build.Request{}, "/api/root", "root five", ""},
		"functions, package": {build.Request{RootDir: "fn"}, "/api/lib", "fn five", ""},
		"a failed build":     {build.Request{Static: true, RootDir: "bad"}, "", "", "sh: 1: no-such-tool: not found"},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			r := tc.req
			r.RepoURL, r.Ref, r.ImageTag, r.CacheKey, r.SecretsHash, r.Log = dir, "main", tag(t), key, hash, &log
			_, err := b.Build(t.Context(), r)
			if tc.fails != "" {
				if got := build.Reason(log.String()); !errors.Is(err, build.ErrBuildx) || got != tc.fails {
					t.Errorf("%v, reason %q, want %q\n%s", err, got, tc.fails, log.String())
				}
				return
			}
			if err != nil {
				t.Fatalf("Build: %v\n%s", err, log.String())
			}
			get := serveStatic
			if !r.Static {
				get = func(t *testing.T, img string) func(string) (int, string) { return serveImage(t, img, "") }
			}
			if code, body := get(t, r.ImageTag)(tc.path); strings.TrimSpace(body) != tc.want {
				t.Errorf("%d %q, want %q", code, body, tc.want)
			}
		})
	}
}

// The same in a Next.js app at the root of a workspace.
func TestBuildNextWorkspaceRoot(t *testing.T) {
	dir := fixtureRepo(t, "next-npm")
	edit := func(name string, change func(m map[string]any)) {
		t.Helper()
		var m map[string]any
		b, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // G304: the test's own repo
		if err == nil {
			err = json.Unmarshal(b, &m)
		}
		if err != nil {
			t.Fatal(err)
		}
		change(m)
		b, _ = json.Marshal(m)
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root := func(m map[string]any) {
		m["workspaces"] = []string{"lib"}
		m["dependencies"].(map[string]any)["@hanrel-test/lib"] = "*"
	}
	edit("package.json", root)
	edit("package-lock.json", func(m map[string]any) {
		pkgs := m["packages"].(map[string]any)
		root(pkgs[""].(map[string]any))
		pkgs["lib"] = map[string]any{"name": "@hanrel-test/lib", "version": "1.0.0"}
		pkgs["node_modules/@hanrel-test/lib"] = map[string]any{"resolved": "lib", "link": true}
	})
	if err := os.Mkdir(filepath.Join(dir, "lib"), 0o750); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"lib/package.json": `{"name":"@hanrel-test/lib","version":"1.0.0","main":"dist/index.js","scripts":{"prepare":"mkdir -p dist && cp index.js dist/"}}`,
		"lib/index.js":     "module.exports = 'from lib';",
		"app/page.tsx":     "// @ts-nocheck\nimport lib from '@hanrel-test/lib';\nexport default function Page() { return <p>{lib}</p>; }\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commit(t, dir)
	var log bytes.Buffer
	b := &build.Builder{AllowLocal: true}
	img := tag(t)
	if _, err := b.Build(t.Context(), build.Request{RepoURL: dir, Ref: "main", ImageTag: img, CacheKey: "t-" + randHex(t), SecretsHash: randHex(t), Log: &log}); err != nil {
		t.Fatalf("Build: %v\n%s", err, log.String())
	}
	if code, body := serveImage(t, img, "")("/"); code != 200 || !strings.Contains(body, "from lib") {
		t.Errorf("%d %s", code, body)
	}
}

// Railpack runs npm install by itself, lockfile or not. An app that needs a
// package of its repo gets npm ci, unless the repo has a command of its own.
func TestRailpackWorkspaceInstallsFrozen(t *testing.T) {
	for _, kind := range []string{"", "own command", "yarn by engines"} {
		own := kind == "own command"
		dir := t.TempDir()
		files := map[string]string{
			"package.json":      `{"private":true,"workspaces":["lib"],"scripts":{"start":"node server.js"},"dependencies":{"@hanrel-test/lib":"*"}}`,
			"package-lock.json": `{"lockfileVersion":3,"requires":true,"packages":{"":{"workspaces":["lib"],"dependencies":{"@hanrel-test/lib":"*"}},"lib":{"name":"@hanrel-test/lib","version":"1.0.0"},"node_modules/@hanrel-test/lib":{"resolved":"lib","link":true}}}`,
			"lib/package.json":  `{"name":"@hanrel-test/lib","version":"1.0.0"}`,
			"lib/index.js":      "module.exports = 'from lib';",
			"server.js":         "const s = require('@hanrel-test/lib'); require('http').createServer((q, r) => r.end(s)).listen(process.env.PORT);",
		}
		want, not := "npm ci", "npm install"
		if own {
			files["railpack.json"] = `{"steps":{"install":{"commands":[{"src":".","dest":"."},"npm install --no-audit"]}}}`
			want, not = "npm install --no-audit", "npm ci"
		}
		if kind == "yarn by engines" { // Railpack takes it over npm's lockfile
			files["package.json"] = strings.Replace(files["package.json"], "{", `{"engines":{"yarn":"1.x"},`, 1)
		}
		for name, body := range files {
			if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		run(t, dir, "git", "init", "-q", "-b", "main")
		commit(t, dir)
		b, _ := railpackBuilder(t)
		img := tag(t)
		log, err := buildRailpack(t, b, dir, img, "t-"+randHex(t))
		if kind == "yarn by engines" {
			if !errors.Is(err, validate.ErrInvalid) || !strings.Contains(err.Error(), "Railpack would install it with yarn") {
				t.Errorf("%v\n%s", err, log)
			}
			continue
		}
		if err != nil {
			t.Fatalf("Build: %v\n%s", err, log)
		}
		steps := strings.Join(regexp.MustCompile(`(?m)^#[0-9]+ npm .*$`).FindAllString(log, -1), "\n") // the commands buildx ran
		if !strings.Contains(steps, want) || strings.Contains(steps, not) {
			t.Errorf("own command %v: want %q, not %q:\n%s", own, want, not, log)
		}
		if _, body := serveImage(t, img, "")("/"); body != "from lib" {
			t.Errorf("%q", body)
		}
	}
}
