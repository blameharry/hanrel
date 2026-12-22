//go:build rootless

package build

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestRailpackGate reruns the Railpack spike against rootless Docker as user
// hanrel (CI job rootless): the pinned planner image plans each fixture, the
// node plan builds through the frontend pinned by digest, and a source-only
// change rebuilds from cache.
func TestRailpackGate(t *testing.T) {
	ctx := t.Context()
	if out, err := dockerCmd(ctx, "info", "--format", "{{json .SecurityOptions}}"); err != nil || !strings.Contains(out, "name=rootless") {
		t.Fatalf("not rootless docker: %v\n%s", err, out)
	}
	fixtures := t.TempDir()
	if err := os.CopyFS(fixtures, os.DirFS("testdata/gate")); err != nil {
		t.Fatal(err)
	}
	// The planner runs as uid 65532 in the container, an unrelated subuid
	// on the host: fixtures must be world readable, the out dir writable.
	root, err := os.OpenRoot(fixtures)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if d.IsDir() {
			mode = 0o755
		}
		return root.Chmod(p, mode)
	}); err != nil {
		t.Fatal(err)
	}

	const planner = "hanrel-gate/planner:test"
	var nodePlan []byte
	ok := t.Run("planner", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), plannerDockerfile, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := dockerCmd(ctx, "buildx", "build", "--builder", "default", "--load", "--provenance=false", "-t", planner, dir); err != nil {
			t.Fatalf("build planner: %v\n%s", err, out)
		}
		for _, app := range []string{"next", "python", "go"} {
			out := t.TempDir()
			if err := os.Chmod(out, 0o777); err != nil { //nolint:gosec // the container's subuid must write here
				t.Fatal(err)
			}
			pctx, cancel := context.WithTimeout(ctx, 120*time.Second)
			// No --network none: railpack resolves versions with mise, which
			// needs the network (mise-versions, nodejs.org, GitHub), and it
			// builds mise's env from scratch, so MISE_OFFLINE never reaches
			// it; a warmed cache only helps until its TTL. Approved
			// fallback: bridge network, behind the egress table from Task 9.
			// No --read-only: railpack writes mise's lock files next to the
			// checked mise binary in /tmp/railpack/mise, so that dir must be
			// writable and keep the image's contents. A tmpfs there hides
			// the binary (railpack would download an unchecked one, issue
			// #867), and an anonymous volume fails copy-up under rootless
			// ("failed to set xattr system.posix_acl_default"). The
			// writable layer is discarded by --rm.
			log, err := dockerCmd(pctx, "run", "--rm", "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true",
				"-v", filepath.Join(fixtures, app)+":/src:ro", "-v", out+":/out",
				planner, "prepare", "/src", "--plan-out", "/out/plan.json", "--info-out", "/out/info.json")
			cancel()
			if err != nil {
				t.Errorf("%s: prepare: %v\n%s", app, err, log)
				continue
			}
			plan, err := os.ReadFile(filepath.Join(out, "plan.json")) //nolint:gosec // G304: our own temp dir
			var v map[string]any
			if err == nil {
				err = json.Unmarshal(plan, &v)
			}
			if err != nil {
				t.Errorf("%s: plan.json: %v", app, err)
				continue
			}
			t.Logf("%s: planned in container", app)
			if app == "next" {
				nodePlan = plan
				t.Logf("node plan:\n%s", plan)
			}
		}
	})
	// Fail closed on a mise the image did not check: if railpack ever
	// expects another mise version than the one baked in (a railpack bump
	// without a mise bump), it silently downloads an unchecked mise, and
	// with network the planner still passes. Offline, the baked binary must
	// be the one that runs (and fails on version lookup); a download
	// attempt fails with "failed to ensure mise is installed".
	ok = ok && t.Run("mise-baked", func(t *testing.T) {
		m := regexp.MustCompile(`(?m)^ARG MISE_VERSION=(\S+)$`).FindSubmatch(plannerDockerfile)
		if m == nil {
			t.Fatal("planner Dockerfile has no ARG MISE_VERSION")
		}
		out := t.TempDir()
		if err := os.Chmod(out, 0o777); err != nil { //nolint:gosec // the container's subuid must write here
			t.Fatal(err)
		}
		pctx, cancel := context.WithTimeout(ctx, 120*time.Second)
		defer cancel()
		log, err := dockerCmd(pctx, "run", "--rm", "--network", "none", "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true",
			"-v", filepath.Join(fixtures, "python")+":/src:ro", "-v", out+":/out",
			planner, "prepare", "/src", "--plan-out", "/out/plan.json", "--info-out", "/out/info.json")
		if err == nil {
			t.Fatalf("offline prepare succeeded, expected mise's network error:\n%s", log)
		}
		if strings.Contains(log, "failed to ensure mise is installed") {
			t.Fatalf("railpack tried to download its own mise; the baked mise-%s is not the version it expects:\n%s", m[1], log)
		}
		if want := "failed to run mise command '/tmp/railpack/mise/mise-" + string(m[1]) + " "; !strings.Contains(log, want) {
			t.Fatalf("offline prepare did not run the baked mise (want %q):\n%s", want, log)
		}
	})
	if !ok || nodePlan == nil {
		t.Fatal("planner failed; skipping builds")
	}

	pinned := filepath.Join(t.TempDir(), "plan.json")
	src := filepath.Join(fixtures, "next")
	var cold time.Duration
	ok = t.Run("frontend-by-digest", func(t *testing.T) {
		p, err := pinPlanImages(nodePlan)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pinned, p, 0o600); err != nil {
			t.Fatal(err)
		}
		// --no-cache keeps this a real cold build on a box that ran the
		// gate before; the result still seeds the cache for cache-warm.
		start := time.Now()
		if out, err := frontendBuild(ctx, pinned, src, "hanrel-gate/next:1", "--no-cache"); err != nil {
			t.Fatalf("build: %v\n%s", err, out)
		}
		cold = time.Since(start)
		t.Logf("cold build: %s", cold)
		serves(t, "hanrel-gate/next:1")
	})
	if !ok {
		t.Fatal("frontend build failed; skipping cache check")
	}

	t.Run("cache-warm", func(t *testing.T) {
		page := filepath.Join(src, "app", "page.js")
		if err := os.WriteFile(page, fmt.Appendf(nil, "export default function Page() {\n  return <h1>hanrel gate, warm %d</h1>;\n}\n", time.Now().UnixNano()), 0o644); err != nil { //nolint:gosec // fixture
			t.Fatal(err)
		}
		start := time.Now()
		out, err := frontendBuild(ctx, pinned, src, "hanrel-gate/next:2")
		if err != nil {
			t.Fatalf("build: %v\n%s", err, out)
		}
		warm := time.Since(start)
		t.Logf("warm build: %s (cold %s)", warm, cold)
		cached := func(step string) bool {
			m := regexp.MustCompile(`(?m)^#(\d+) ` + regexp.QuoteMeta(step) + `$`).FindStringSubmatch(out)
			if m == nil {
				t.Fatalf("no %q step in log:\n%s", step, out)
			}
			return strings.Contains(out, "\n#"+m[1]+" CACHED\n")
		}
		if !cached("npm install") {
			t.Errorf("install step not CACHED:\n%s", out)
		}
		if cached("npm run build") {
			t.Errorf("build step CACHED, the source change was not seen:\n%s", out)
		}
		if warm*2 >= cold {
			t.Errorf("warm build %s not under half of cold %s", warm, cold)
		}
		serves(t, "hanrel-gate/next:2")
	})
}

// pinPlanImages rewrites every step image to its digest-pinned ref and fails
// on a ref railpackImages does not know.
func pinPlanImages(plan []byte) ([]byte, error) {
	// ponytail: test-only rewrite over untyped JSON; Task 7 owns the real one.
	var raw map[string]any
	if err := json.Unmarshal(plan, &raw); err != nil {
		return nil, err
	}
	steps, _ := raw["steps"].([]any)
	n := 0
	for _, s := range steps {
		step, _ := s.(map[string]any)
		inputs, _ := step["inputs"].([]any)
		for _, i := range inputs {
			in, _ := i.(map[string]any)
			img, isImg := in["image"].(string)
			if !isImg {
				continue
			}
			ref, known := railpackImages[img]
			if !known {
				return nil, fmt.Errorf("plan image %q has no recorded digest", img)
			}
			in["image"] = ref
			n++
		}
	}
	if n == 0 {
		return nil, fmt.Errorf("plan names no images")
	}
	return json.Marshal(raw)
}

func frontendBuild(ctx context.Context, plan, src, tag string, extra ...string) (string, error) {
	args := append([]string{"buildx", "build", "--builder", "default", "--load", "--provenance=false", "--progress", "plain",
		"-t", tag, "--build-arg", "BUILDKIT_SYNTAX=" + railpackFrontend, "--build-arg", "cache-key=gate", "-f", plan}, extra...)
	return dockerCmd(ctx, append(args, src)...)
}

// serves runs image and waits for an HTTP 200 on its published port.
func serves(t *testing.T, image string) {
	t.Helper()
	ctx := t.Context()
	id, err := dockerCmd(ctx, "run", "-d", "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true", "-p", "127.0.0.1::3000", image)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, id)
	}
	id = strings.TrimSpace(id)
	defer func() {
		if out, err := dockerCmd(context.Background(), "rm", "-f", id); err != nil {
			t.Logf("rm %s: %v\n%s", id, err, out)
		}
	}()
	port, err := dockerCmd(ctx, "port", id, "3000/tcp")
	if err != nil {
		t.Fatalf("port: %v\n%s", err, port)
	}
	url := "http://" + strings.TrimSpace(strings.SplitN(port, "\n", 2)[0]) + "/"
	deadline := time.Now().Add(60 * time.Second)
	for {
		resp, err := http.Get(url) //nolint:gosec // loopback URL from docker port
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			logs, _ := dockerCmd(context.Background(), "logs", id)
			t.Fatalf("%s did not answer 200 on %s: %v\n%s", image, url, err, logs)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func dockerCmd(ctx context.Context, args ...string) (string, error) {
	//nolint:gosec // G204: fixed binary, no shell; args are test literals and temp paths.
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = childEnv(false, "")
	cmd.WaitDelay = waitDelay
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}
