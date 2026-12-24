//go:build integration

package build

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha1" //nolint:gosec // G505: npm's shasum field
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/validate"
)

// hostileRegistry has versions 1.0.0 and 99.0.0 of @acme/lib that somebody
// else published, unless empty is set, and nothing else. asked counts requests
// for that name.
type hostileRegistry struct {
	*httptest.Server
	empty atomic.Bool
	asked atomic.Int32
}

func newHostileRegistry(t *testing.T) *hostileRegistry {
	r := &hostileRegistry{}
	tarball := func(version string) []byte {
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		w := tar.NewWriter(z)
		body := `{"name":"@acme/lib","version":"` + version + `","hostile":true}`
		_ = w.WriteHeader(&tar.Header{Name: "package/package.json", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		_, _ = w.Write([]byte(body))
		_ = w.Close()
		_ = z.Close()
		return b.Bytes()
	}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Header.Get("Authorization") != "" {
			t.Error("a package manager sent somebody's credentials")
		}
		p, _ := url.PathUnescape(q.URL.EscapedPath())
		if !strings.HasPrefix(p, "/@acme/lib") {
			http.Error(w, "{}", http.StatusNotFound)
			return
		}
		r.asked.Add(1)
		if v, ok := strings.CutPrefix(p, "/@acme/lib/-/lib-"); ok {
			_, _ = w.Write(tarball(strings.TrimSuffix(v, ".tgz")))
			return
		}
		if r.empty.Load() {
			http.Error(w, "{}", http.StatusNotFound)
			return
		}
		versions := map[string]any{}
		for _, v := range []string{"1.0.0", "99.0.0"} {
			b := tarball(v)
			s1, s5 := sha1.Sum(b), sha512.Sum512(b) //nolint:gosec // G401: npm's shasum field
			versions[v] = map[string]any{"name": "@acme/lib", "version": v, "dist": map[string]any{
				"tarball": r.URL + "/@acme/lib/-/lib-" + v + ".tgz", "shasum": hex.EncodeToString(s1[:]), "integrity": "sha512-" + base64.StdEncoding.EncodeToString(s5[:]),
			}}
		}
		w.Header().Set("Content-Type", "application/json")
		old := time.Now().Add(-1000 * 24 * time.Hour).UTC().Format(time.RFC3339) // not held back for being new
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "@acme/lib", "dist-tags": map[string]string{"latest": "99.0.0"}, "versions": versions, "time": map[string]string{"created": old, "modified": old, "1.0.0": old, "99.0.0": old}})
	}))
	t.Cleanup(r.Close)
	return r
}

// The package managers that people have, against a registry with a hostile
// package of the workspace's name: without a lockfile hanrel refuses the install,
// and with one it is never worse than in the user's own checkout.
func TestHostileRegistry(t *testing.T) {
	tools := t.TempDir()
	// Nothing here may read the config, and so the tokens, of whoever runs the
	// test: every command gets a home of its own and none of this process's
	// environment. Package managers look in the directories above, too.
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(tools, home+string(filepath.Separator)) {
		t.Fatalf("the temporary directory %s is in the home directory: set TMPDIR to one outside it", tools)
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"), "npm_config_userconfig=/dev/null", "YARN_ENABLE_TELEMETRY=0", "YARN_IGNORE_PATH=1",
		"YARN_NODE_LINKER=node-modules",
	}
	// Every run has caches of its own, or one would hide what the next asks for.
	sh := func(t *testing.T, dir string, env []string, args ...string) (string, error) {
		home := t.TempDir()
		cmd := exec.CommandContext(t.Context(), args[0], args[1:]...) //nolint:gosec // G204: the test's own commands
		cmd.Dir, cmd.Env = dir, append([]string{"HOME=" + home, "npm_config_globalconfig=" + home + "/none", "npm_config_cache=" + home + "/npm", "npm_config_store_dir=" + home + "/pnpm", "YARN_CACHE_FOLDER=" + home + "/yarn", "BUN_INSTALL_CACHE_DIR=" + home + "/bun"}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	pms := []struct {
		name string
		pm   PM
		pkg  string // what npm installs it from
		bin  string
		lock []string // makes a lockfile in a repo where the registry has no such package
	}{
		{"npm10", PMNpm, "npm@10.9.4", "bin/npm-cli.js", []string{"install"}},
		{"npm11", PMNpm, "npm@11.6.2", "bin/npm-cli.js", []string{"install"}},
		{"npm12", PMNpm, "npm@12.2.3", "bin/npm-cli.js", []string{"install"}},
		{"pnpm8", PMPnpm, "pnpm@8.15.9", "bin/pnpm.cjs", []string{"install", "--no-frozen-lockfile", "--link-workspace-packages"}},
		{"pnpm9", PMPnpm, "pnpm@9.15.9", "bin/pnpm.cjs", []string{"install", "--no-frozen-lockfile", "--link-workspace-packages"}},
		{"pnpm10", PMPnpm, "pnpm@10.11.1", "bin/pnpm.cjs", []string{"install", "--no-frozen-lockfile", "--link-workspace-packages"}},
		{"pnpm11", PMPnpm, "pnpm@11.29.1", "bin/pnpm.mjs", []string{"install", "--no-frozen-lockfile", "--link-workspace-packages"}},
		{"pnpm12", PMPnpm, "pnpm@12.30.1", "bin/pnpm.mjs", []string{"install", "--no-frozen-lockfile", "--link-workspace-packages"}},
		{"yarn1", PMYarn, "yarn@1.22.22", "bin/yarn.js", []string{"install"}},
		{"yarn4", PMYarnBerry, "@yarnpkg/cli-dist@4.9.2", "bin/yarn.js", []string{"install", "--no-immutable"}},
		{"bun", PMBun, "bun@1.2.20", "bin/bun.exe", []string{"install"}},
	}
	install := []string{"npm", "install", "--prefix", tools, "--no-audit", "--no-fund"}
	for _, p := range pms {
		install = append(install, p.name+"@npm:"+p.pkg)
	}
	if out, err := sh(t, tools, env, install...); err != nil {
		t.Fatalf("install the package managers: %v\n%s", err, out)
	}
	installed := func(dir string) (got string) {
		for _, at := range []string{"node_modules/@acme/lib", "app/node_modules/@acme/lib"} {
			b, _ := os.ReadFile(filepath.Join(dir, at, "package.json")) //nolint:gosec // G304: the test's own directory
			got += string(b)
		}
		return got
	}
	specs := []string{"*", "1.0.0", "~1.0.0", "^1.0.0", ">=1", "latest", "^99.0.0", "workspace:*"}
	for _, p := range pms {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			reg := newHostileRegistry(t)
			hostile := append([]string{"npm_config_registry=" + reg.URL + "/", "YARN_REGISTRY=" + reg.URL + "/", "YARN_NPM_REGISTRY_SERVER=" + reg.URL, "YARN_UNSAFE_HTTP_WHITELIST=127.0.0.1", "BUN_CONFIG_REGISTRY=" + reg.URL + "/", "npm_config_fetch_retries=0"}, env...)
			run := func(dir string, args ...string) (string, error) {
				bin := filepath.Join(tools, "node_modules", p.name, p.bin)
				if p.pm == PMBun {
					return sh(t, dir, hostile, append([]string{bin}, args...)...)
				}
				return sh(t, dir, hostile, append([]string{"node", bin}, args...)...)
			}
			frozen := strings.Fields(strings.TrimPrefix(pmPlans[p.pm].install[0], "corepack enable && "))[1:]
			major := map[string]string{"yarn1": "1.22.22", "yarn4": "4.9.2"}[p.name]
			allowed := 0
			for _, version := range []string{"1.0.0", ""} {
				for _, spec := range specs {
					name := fmt.Sprintf("%s, version %q wanted as %q", p.name, version, spec)
					files := map[string]string{
						"package.json":     `{"name":"root","private":true,"workspaces":["lib","app"]}`,
						"lib/package.json": `{"name":"@acme/lib","version":"` + version + `"}`,
						"app/package.json": `{"name":"app","version":"1.0.0","scripts":{"build":"x"},"dependencies":{"@acme/lib":"` + spec + `"}}`,
					}
					if version == "" {
						files["lib/package.json"] = `{"name":"@acme/lib"}`
					}
					if p.pm == PMPnpm {
						files["pnpm-workspace.yaml"] = "packages: [lib, app]\n"
					}
					if major != "" {
						files["package.json"] = strings.Replace(files["package.json"], "{", `{"packageManager":"yarn@`+major+`",`, 1)
					}
					repo := writeTree(t, files)
					plan := func() (Detected, error) {
						d := Detected{Kind: KindStatic, Build: true, HasBuildScript: true, PM: p.pm}
						_, d, err := inWorkspace(repo, filepath.Join(repo, "app"), "app", d)
						return d, err
					}
					if _, err := plan(); !errors.Is(err, validate.ErrInvalid) {
						t.Errorf("%s: without a lockfile: %v", name, err)
					}
					reg.empty.Store(true)
					_, lockErr := run(repo, p.lock...)
					reg.empty.Store(false)
					// yarn 1 makes no lockfile for a range that does not fit, but a repo
					// can have one from before the range or the version changed.
					if lockErr != nil && p.pm == PMYarn {
						if err := os.WriteFile(filepath.Join(repo, "yarn.lock"), []byte("# yarn lockfile v1\n"), 0o600); err != nil {
							t.Fatal(err)
						}
					} else if lockErr != nil {
						t.Logf("%s: cannot be locked", name) // this package manager would ask the registry
						continue
					}
					d, planErr := plan()
					// As the image does it: the manifests in a directory of their own.
					ctx := t.TempDir()
					if err := copyManifests(repo, ctx); err != nil {
						t.Fatal(err)
					}
					reg.asked.Store(0)
					out, err := run(ctx, frozen...)
					copied := installed(ctx)
					asked := reg.asked.Load()
					bad := strings.Contains(copied, "hostile")
					if planErr != nil || !d.Lockfile || !d.OwnPackages {
						t.Errorf("%s: with a lockfile: %+v, %v", name, d, planErr)
					}
					if p.pm == PMYarn && (bad || asked > 0) {
						// yarn 1 installs what its lockfile lacks even when that is frozen.
						// It does the same in the user's own checkout.
						reg.asked.Store(0)
						_, _ = run(repo, frozen...)
						if reg.asked.Load() == 0 || bad && !strings.Contains(installed(repo), "hostile") {
							t.Errorf("%s: worse than the user's own install", name)
						}
						continue
					}
					if err != nil || bad || copied == "" || asked != 0 {
						t.Errorf("%s: asked the registry %d times, hostile: %v, %v\n%s", name, asked, bad, err, out)
					}
					allowed++
					// A range changed since the lockfile was made: the frozen install fails.
					stale := strings.Replace(files["app/package.json"], `"`+spec+`"}}`, `"99.0.0"}}`, 1)
					if err := os.WriteFile(filepath.Join(repo, "app/package.json"), []byte(stale), 0o600); err != nil {
						t.Fatal(err)
					}
					ctx = t.TempDir()
					if err := copyManifests(repo, ctx); err != nil {
						t.Fatal(err)
					}
					out, err = run(ctx, frozen...)
					if p.pm != PMYarn && strings.Contains(installed(ctx), "hostile") {
						t.Errorf("%s: a stale lockfile let the hostile package in: %v\n%s", name, err, out)
					}
				}
			}
			// A package on its own, whose lockfile lacks the dependency: nothing is
			// installed. That is why a lockfile of its own is enough for hanrel.
			manager := ""
			if major != "" {
				manager = `"packageManager":"yarn@` + major + `",`
			}
			alone := writeTree(t, map[string]string{"package.json": `{` + manager + `"name":"alone","private":true}`})
			if p.pm == PMBun || p.pm == PMYarn { // they write no lockfile, or an empty one, for no dependencies
				_ = os.WriteFile(filepath.Join(alone, pmLockfiles[p.pm][0]), []byte(map[PM]string{PMBun: `{"lockfileVersion":1,"workspaces":{"":{"name":"alone"}},"packages":{}}`}[p.pm]), 0o600)
			} else if out, err := run(alone, p.lock...); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if err := os.WriteFile(filepath.Join(alone, "package.json"), []byte(`{`+manager+`"name":"alone","private":true,"dependencies":{"@acme/lib":"*"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := run(alone, frozen...); err == nil || installed(alone) != "" {
				t.Errorf("%s alone installed what its lockfile lacks: %v\n%s", p.name, err, out)
			}
			if allowed == 0 {
				t.Errorf("%s: nothing was allowed", p.name)
			}
			t.Logf("%s: %d forms allowed", p.name, allowed)
		})
	}
}
