package build

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/validate"
)

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestDetect(t *testing.T) {
	const next = `{"dependencies":{"next":"15.0.0","react":"19.0.0"},"scripts":{"build":"next build"}}`
	for _, c := range []struct {
		name    string
		files   map[string]string
		want    Detected
		wantErr error
	}{
		{"dockerfile wins over next", map[string]string{"Dockerfile": "FROM scratch\n", "package.json": next}, Detected{Kind: KindDockerfile}, nil},
		{"next npm", map[string]string{"package.json": next, "package-lock.json": "{}"}, Detected{Kind: KindNext, PM: PMNpm, Lockfile: true, HasBuildScript: true}, nil},
		{"next pnpm", map[string]string{"package.json": next, "pnpm-lock.yaml": ""}, Detected{Kind: KindNext, PM: PMPnpm, Lockfile: true, HasBuildScript: true}, nil},
		{"next export", map[string]string{"package.json": next, "package-lock.json": "{}", "next.config.mjs": "export default {\n  output: 'export',\n}\n"}, Detected{Kind: KindStatic, PM: PMNpm, Lockfile: true, Build: true, HasBuildScript: true}, nil},
		{"next export no build script", map[string]string{"package.json": `{"dependencies":{"next":"15.0.0"}}`, "next.config.mjs": "export default { output: 'export' }\n"}, Detected{Kind: KindStatic, PM: PMNpm, Build: true}, nil},
		{"next standalone config", map[string]string{"package.json": next, "package-lock.json": "{}", "next.config.ts": "export default { output: \"standalone\" }\n"}, Detected{Kind: KindNext, PM: PMNpm, Lockfile: true, HasBuildScript: true}, nil},
		{"vite yarn berry", map[string]string{"package.json": `{"devDependencies":{"vite":"6"},"scripts":{"build":"vite build"}}`, "yarn.lock": "", ".yarnrc.yml": ""}, Detected{Kind: KindStatic, PM: PMYarnBerry, Lockfile: true, Build: true, HasBuildScript: true}, nil},
		{"vite yarn classic", map[string]string{"package.json": `{"devDependencies":{"vite":"6"},"scripts":{"build":"vite build"}}`, "yarn.lock": ""}, Detected{Kind: KindStatic, PM: PMYarn, Lockfile: true, Build: true, HasBuildScript: true}, nil},
		{"vite without build script", map[string]string{"package.json": `{"devDependencies":{"vite":"6"}}`}, Detected{Kind: KindRailpack, PM: PMNpm}, nil},
		{"sveltekit", map[string]string{"package.json": `{"devDependencies":{"@sveltejs/kit":"2"},"scripts":{"build":"vite build"}}`, "bun.lockb": ""}, Detected{Kind: KindRailpack, PM: PMBun, Lockfile: true}, nil},
		{"express", map[string]string{"package.json": `{"dependencies":{"express":"5"}}`, "package-lock.json": "{}"}, Detected{Kind: KindRailpack, PM: PMNpm, Lockfile: true}, nil},
		{"index.html only", map[string]string{"index.html": "<h1>hi</h1>"}, Detected{Kind: KindStatic}, nil},
		{"index.html with go.mod", map[string]string{"index.html": "<h1>hi</h1>", "go.mod": "module x\n"}, Detected{Kind: KindRailpack}, nil},
		{"packageManager beats lockfile", map[string]string{"package.json": `{"dependencies":{"next":"15"},"packageManager":"pnpm@9.15.0"}`, "package-lock.json": "{}"}, Detected{Kind: KindNext, PM: PMPnpm}, nil},
		{"packageManager with hash", map[string]string{"package.json": `{"dependencies":{"next":"15"},"packageManager":"pnpm@9.15.0+sha512.76e2379760a4328ec4415815bcd6628dee727af3779aaa4c914e3944156c4299921a89f976381ee107d41f12cfa4b66681ca9c718f0668fa0831ed4c6d8ba56c"}`, "pnpm-lock.yaml": ""}, Detected{Kind: KindNext, PM: PMPnpm, Lockfile: true}, nil},
		{"packageManager injection", map[string]string{"package.json": `{"dependencies":{"next":"15"},"packageManager":"evil; rm"}`}, Detected{}, validate.ErrInvalid},
		{"packageManager unknown name", map[string]string{"package.json": `{"dependencies":{"next":"15"},"packageManager":"deno@2.0.0"}`}, Detected{}, validate.ErrInvalid},
		{"packageManager not a string", map[string]string{"package.json": `{"packageManager":42}`}, Detected{}, validate.ErrInvalid},
		{"yarn berry by packageManager", map[string]string{"package.json": `{"dependencies":{"next":"15"},"packageManager":"yarn@4.5.0"}`, "yarn.lock": ""}, Detected{Kind: KindNext, PM: PMYarnBerry, Lockfile: true}, nil},
		{"yarn classic by packageManager", map[string]string{"package.json": `{"dependencies":{"next":"15"},"packageManager":"yarn@1.22.22"}`}, Detected{Kind: KindNext, PM: PMYarn}, nil},
		{"no lockfile", map[string]string{"package.json": next}, Detected{Kind: KindNext, PM: PMNpm, HasBuildScript: true}, nil},
		{"invalid json", map[string]string{"package.json": `{"dependencies":`}, Detected{}, validate.ErrInvalid},
		{"empty dir", map[string]string{}, Detected{Kind: KindRailpack}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := Detect(writeFiles(t, c.files))
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("got %+v, %v; want %v", got, err, c.wantErr)
				}
				return
			}
			if err != nil || got != c.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, c.want)
			}
		})
	}
}

func TestDetectSymlinks(t *testing.T) {
	for _, name := range []string{"Dockerfile", ".dockerignore", "Dockerfile.dockerignore"} {
		dir := writeFiles(t, map[string]string{"index.html": "hi", "Dockerfile": "FROM scratch"})
		if name == "Dockerfile" {
			dir = writeFiles(t, map[string]string{"index.html": "hi"})
		}
		if err := os.Symlink("/etc/passwd", filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		if _, err := Detect(dir); !errors.Is(err, validate.ErrInvalid) {
			t.Fatalf("symlinked %s: got %v, want ErrInvalid", name, err)
		}
	}

	// A package.json symlink is absent, so index.html alone makes it static.
	outside := writeFiles(t, map[string]string{"package.json": `{"dependencies":{"next":"15"}}`})
	dir := writeFiles(t, map[string]string{"index.html": "hi"})
	if err := os.Symlink(filepath.Join(outside, "package.json"), filepath.Join(dir, "package.json")); err != nil {
		t.Fatal(err)
	}
	if got, err := Detect(dir); err != nil || got != (Detected{Kind: KindStatic}) {
		t.Fatalf("symlinked package.json: got %+v, %v; want static", got, err)
	}

	// Symlinked lockfile and next.config are absent too.
	dir = writeFiles(t, map[string]string{"package.json": `{"dependencies":{"next":"15"}}`})
	cfg := writeFiles(t, map[string]string{"c": "module.exports = { output: 'export' }"})
	for _, l := range [][2]string{{"/etc/passwd", "pnpm-lock.yaml"}, {filepath.Join(cfg, "c"), "next.config.js"}} {
		if err := os.Symlink(l[0], filepath.Join(dir, l[1])); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := Detect(dir); err != nil || got != (Detected{Kind: KindNext, PM: PMNpm}) {
		t.Fatalf("symlinked lockfile/config: got %+v, %v; want plain next npm", got, err)
	}

	big := `{"name":"x","description":"` + strings.Repeat("a", 2<<20) + `"}`
	if _, err := Detect(writeFiles(t, map[string]string{"package.json": big})); !errors.Is(err, validate.ErrInvalid) {
		t.Fatalf("2 MiB package.json: got %v, want ErrInvalid", err)
	}
	bigCfg := "module.exports = {}\n//" + strings.Repeat("a", 300<<10)
	if _, err := Detect(writeFiles(t, map[string]string{"package.json": `{"dependencies":{"next":"15"}}`, "next.config.js": bigCfg})); !errors.Is(err, validate.ErrInvalid) {
		t.Fatalf("300 KiB next.config.js: got %v, want ErrInvalid", err)
	}
}

// A service's rootDir and dockerfile never lead out of the checkout.
func TestInRepoRefusesSymlinks(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dir, "apps", "api"), 0o750))
	must(os.WriteFile(filepath.Join(dir, "apps", "api", "Dockerfile.prod"), []byte("FROM scratch\n"), 0o600))
	must(os.WriteFile(filepath.Join(outside, "Dockerfile"), []byte("secret"), 0o600))
	must(os.Symlink(outside, filepath.Join(dir, "link")))
	must(os.Symlink(filepath.Join(outside, "Dockerfile"), filepath.Join(dir, "apps", "Dockerfile")))

	if got, err := inRepo(dir, "apps/api", true); err != nil || got != filepath.Join(dir, "apps", "api") {
		t.Fatalf("apps/api: %q %v", got, err)
	}
	if d, err := detect(dir, "apps/api/Dockerfile.prod"); err != nil || d.Kind != KindDockerfile {
		t.Fatalf("dockerfile: %+v %v", d, err)
	}
	for rel, wantDir := range map[string]bool{"link": true, "link/x": true, "missing": true, "apps/api/Dockerfile.prod": true, "apps/Dockerfile": false, "link/Dockerfile": false, "apps": false} {
		if got, err := inRepo(dir, rel, wantDir); !errors.Is(err, validate.ErrInvalid) {
			t.Errorf("%s: %q %v", rel, got, err)
		}
	}
	must(os.Symlink(filepath.Join(outside, "Dockerfile"), filepath.Join(dir, "apps", "api", "Dockerfile.prod.dockerignore")))
	if _, err := detect(dir, "apps/api/Dockerfile.prod"); !errors.Is(err, validate.ErrInvalid) {
		t.Errorf("symlinked .dockerignore: %v", err)
	}
}

func TestDetectStatic(t *testing.T) {
	for name, tc := range map[string]struct {
		files   map[string]string
		publish string
		want    Detected
		err     bool
	}{
		"plain site":              {map[string]string{"index.html": ""}, "", Detected{Kind: KindStatic}, false},
		"source without a script": {map[string]string{"index.html": "", "package.json": `{"scripts":{"biuld":"x"}}`}, "", Detected{}, true},
		"another language":        {map[string]string{"main.go": "", "go.mod": "module x\n", "index.html": ""}, "", Detected{}, true},
		"no index":                {map[string]string{"notes.txt": ""}, "", Detected{}, true},
		"root with a Dockerfile":  {map[string]string{"Dockerfile": "FROM x\n", "index.html": ""}, "", Detected{}, true},
		"any build script":        {map[string]string{"package.json": `{"devDependencies":{"astro":"5"},"scripts":{"build":"astro build"}}`, "pnpm-lock.yaml": ""}, "site", Detected{Kind: KindStatic, PM: PMPnpm, Lockfile: true, Build: true, HasBuildScript: true, Publish: "site"}, false},
		"missing publish path":    {map[string]string{"index.html": ""}, "public", Detected{}, true},
		"publish path is a file":  {map[string]string{"index.html": ""}, "index.html", Detected{}, true},
	} {
		if got, err := detectStatic(writeFiles(t, tc.files), tc.publish); (err != nil) != tc.err || got != tc.want {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
	df, err := renderDockerfile(Detected{Kind: KindStatic, PM: PMNpm, Build: true, HasBuildScript: true, Publish: "apps/site/dist"}, "k", nil)
	if err != nil || !strings.Contains(string(df), `RUN ["cp", "-R", "--", "/app/apps/site/dist", "/hanrel-out"]`) || strings.Contains(string(df), "for d in") {
		t.Fatalf("%v\n%s", err, df)
	}
	// Without a publish path the directory is searched for. Neither form may
	// preserve permissions: a rootless builder refuses to copy an ACL.
	df, err = renderDockerfile(Detected{Kind: KindStatic, PM: PMNpm, Build: true, HasBuildScript: true}, "k", nil)
	if err != nil || !strings.Contains(string(df), `cp -R "$d" /hanrel-out`) {
		t.Fatalf("%v\n%s", err, df)
	}
	if _, err := renderDockerfile(Detected{Kind: KindStatic, Publish: `x" ]; RUN evil`}, "k", nil); !errors.Is(err, validate.ErrInvalid) {
		t.Fatalf("hostile publish path: %v", err)
	}
}
