//go:build integration

package build_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/build"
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
