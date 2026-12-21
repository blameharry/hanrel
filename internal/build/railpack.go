package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/validate"
)

const (
	plannerTimeout = 2 * time.Minute
	maxPlan        = 4 << 20   // plan.json read cap
	maxInfo        = 1 << 20   // info.json read cap
	maxPlannerLog  = 256 << 10 // planner output copied to the deploy log
	railpackPrefix = "ghcr.io/railwayapp/railpack-"
)

// plannerTag names the planner image by railpack version and the hash of the
// embedded Dockerfile, so any change to the Dockerfile builds a new image.
func plannerTag() string {
	sum := sha256.Sum256(plannerDockerfile)
	return "hanrel-internal/railpack-planner:" + RailpackVersion + "-" + hex.EncodeToString(sum[:])[:12]
}

// ensurePlanner builds the planner image once, if the daemon does not have it.
func (b *Builder) ensurePlanner(ctx context.Context, log io.Writer) error {
	b.plannerMu.Lock()
	defer b.plannerMu.Unlock()
	ok, err := b.Runtime.ImageExists(ctx, plannerTag())
	if err != nil || ok {
		return err
	}
	_, _ = fmt.Fprintf(log, "hanrel: building the railpack planner image %s\n", plannerTag())
	dir, err := os.MkdirTemp("", "hanrel-planner-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	df := filepath.Join(dir, "Dockerfile")
	if err := os.WriteFile(df, plannerDockerfile, 0o600); err != nil {
		return err
	}
	if err := buildx(ctx, log, buildxArgs(plannerTag(), df, dir, nil)); err != nil {
		return fmt.Errorf("railpack planner image: %w", err)
	}
	return nil
}

// plannerSpec is the exact container prepare runs. Task 1 findings: mise
// resolves versions over the network, so the planner sits on the default
// bridge behind the egress table (and deploy's egress check before every
// build); railpack writes lock files and mise's cache next to the baked,
// checksum-verified mise in /tmp/railpack/mise, so the rootfs is writable (a
// tmpfs there would hide the binary and railpack would download an unchecked
// one, railpack#867). Caps dropped, no-new-privileges and the image's USER
// 65532 come from RunOnce and the image. No env from hanrel: railpack forwards
// GITHUB_TOKEN to mise and builds mise's own HOME, so HOME is inert here.
func plannerSpec(src, out string) runtime.OnceSpec {
	return runtime.OnceSpec{
		Image:          plannerTag(),
		Cmd:            []string{"prepare", "/src", "--plan-out", "/out/plan.json", "--info-out", "/out/info.json"},
		Binds:          []string{src + ":/src:ro", out + ":/out:rw"},
		Env:            []string{"HOME=/root"},
		Network:        "bridge",
		WritableRootfs: true,
	}
}

// prepare runs railpack prepare on src in the planner container and returns
// plan.json. out must be a fresh dir the container uid can write.
func (b *Builder) prepare(ctx context.Context, src, out string, log io.Writer) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, plannerTimeout)
	defer cancel()
	// The planner prints attacker-influenced output: cap what reaches the log.
	code, err := b.Runtime.RunOnce(ctx, plannerSpec(src, out), &capWriter{w: log, left: maxPlannerLog})
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("railpack prepare: timed out after %s", plannerTimeout)
	}
	if err != nil {
		return nil, fmt.Errorf("railpack prepare: %w", err)
	}
	// readCapped: the container wrote these files, so they must be regular
	// files (never a symlink to a hanrel file) and size-capped.
	switch code {
	case 0:
		plan, ok, err := readCapped(out, "plan.json", maxPlan)
		if err != nil || !ok {
			return nil, errors.Join(errors.New("railpack prepare: no plan.json written"), err)
		}
		return plan, nil
	case 1:
		info, _, _ := readCapped(out, "info.json", maxInfo)
		if msg := plannerErrors(info); msg != "" {
			return nil, fmt.Errorf("%w\nrailpack: %s", ErrNoBuildPlan, msg)
		}
		return nil, ErrNoBuildPlan
	case 75:
		return nil, errors.New("railpack prepare: transient failure, retry the deploy")
	default:
		return nil, fmt.Errorf("railpack prepare: exit %d", code)
	}
}

// plannerErrors returns the error level messages from railpack's info.json,
// at most 5, each cut to 500 bytes.
func plannerErrors(info []byte) string {
	var v struct {
		Logs []struct{ Level, Msg string }
	}
	if json.Unmarshal(info, &v) != nil {
		return ""
	}
	var msgs []string
	for _, l := range v.Logs {
		if l.Level != "error" || len(msgs) == 5 {
			continue
		}
		m := l.Msg
		if len(m) > 500 {
			m = m[:500] + "..."
		}
		msgs = append(msgs, m)
	}
	return strings.Join(msgs, "; ")
}

// postProcess rewrites a railpack plan for hanrel, keeping every unknown field:
//   - every "image" naming a railpack image is replaced by its digest pin in
//     railpackImages, or the plan is refused; other images pass through (a
//     repo railpack.json has the same power as a repo Dockerfile);
//   - top level secrets are exactly the user's env keys; install* steps get
//     none (dependency install scripts never see user secrets);
//   - every step gets HANREL_CACHE_KEY=<cacheKey> in its variables: the
//     frontend's cache-key only names cache mounts, and BuildKit's layer key
//     ignores mount ids, so without it two projects with identical inputs
//     would share layers (cross-tenant poisoning). It is the project ID, not
//     a secret; no user key is ever added to variables;
//   - .git is excluded from the build context.
func postProcess(plan []byte, secretKeys []string, cacheKey string) ([]byte, error) {
	if !cacheKeyRe.MatchString(cacheKey) {
		return nil, fmt.Errorf("%w: cache key: must match [a-z0-9_-]{1,64}", validate.ErrInvalid)
	}
	var m map[string]any
	if err := json.Unmarshal(plan, &m); err != nil {
		return nil, fmt.Errorf("railpack plan: %w", err)
	}
	if err := pinImages(m); err != nil {
		return nil, err
	}
	secrets := make([]any, 0, len(secretKeys))
	for _, k := range slices.Sorted(slices.Values(secretKeys)) {
		secrets = append(secrets, k)
	}
	m["secrets"] = secrets

	steps, ok := m["steps"].([]any)
	if m["steps"] != nil && !ok {
		return nil, errors.New("railpack plan: steps is not a list")
	}
	for _, s := range steps {
		step, ok := s.(map[string]any)
		if !ok {
			return nil, errors.New("railpack plan: step is not an object")
		}
		vars, ok := step["variables"].(map[string]any)
		if step["variables"] != nil && !ok {
			return nil, errors.New("railpack plan: step variables is not an object")
		}
		if vars == nil {
			vars = map[string]any{}
		}
		vars["HANREL_CACHE_KEY"] = cacheKey
		step["variables"] = vars
		if name, _ := step["name"].(string); strings.HasPrefix(name, "install") {
			step["secrets"] = []any{}
		}
	}
	exclude, _ := m["exclude"].([]any)
	m["exclude"] = append(exclude, ".git")
	return json.Marshal(m)
}

// pinImages walks the whole plan: an "image" key anywhere is checked, so a
// new place railpack puts images (deploy.base, deploy.inputs) is covered.
func pinImages(v any) error {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			if k == "image" {
				img, ok := x.(string)
				if !ok {
					return errors.New("railpack plan: image is not a string")
				}
				if strings.HasPrefix(img, railpackPrefix) {
					ref, known := railpackImages[img]
					if !known {
						return fmt.Errorf("railpack image %s has no recorded digest (pins.go)", img)
					}
					v[k] = ref
				}
				continue
			}
			if err := pinImages(x); err != nil {
				return err
			}
		}
	case []any:
		for _, x := range v {
			if err := pinImages(x); err != nil {
				return err
			}
		}
	}
	return nil
}

// railpackArgs are the extra buildx args for a plan: the frontend pinned by
// digest, the per-project cache key and the secrets HMAC. Never github-token
// (the frontend exposes it to the build).
func railpackArgs(r Request) ([]string, error) {
	if !hexRe.MatchString(r.SecretsHash) {
		return nil, fmt.Errorf("%w: secrets hash: must be hex", validate.ErrInvalid)
	}
	return []string{
		"--build-arg", "BUILDKIT_SYNTAX=" + railpackFrontend,
		"--build-arg", "cache-key=" + r.CacheKey,
		"--build-arg", "secrets-hash=" + r.SecretsHash,
	}, nil
}

// planRailpack plans src in the planner container and writes the processed
// plan to gen/plan.json. src and out are inside hanrel's 0700 build temp dir;
// the planner runs as uid 65532 (a subuid on the host under rootless), so src
// is made world readable and out world writable. Nothing outside the temp
// dir can reach either.
func (b *Builder) planRailpack(ctx context.Context, tmp, src string, r Request, log io.Writer) (string, []string, error) {
	extra, err := railpackArgs(r)
	if err != nil {
		return "", nil, err
	}
	out, gen := filepath.Join(tmp, "plan-out"), filepath.Join(tmp, "gen")
	for _, d := range []string{out, gen} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return "", nil, err
		}
	}
	if err := os.Chmod(out, 0o777); err != nil { //nolint:gosec // G302: fresh dir inside the 0700 temp dir; the container's subuid writes here.
		return "", nil, err
	}
	if err := shareRead(src); err != nil {
		return "", nil, err
	}
	if err := b.ensurePlanner(ctx, log); err != nil {
		return "", nil, err
	}
	plan, err := b.prepare(ctx, src, out, log)
	if err != nil {
		return "", nil, err
	}
	keys := make([]string, 0, len(r.Env))
	for k := range r.Env {
		keys = append(keys, k)
	}
	if plan, err = postProcess(plan, keys, r.CacheKey); err != nil {
		return "", nil, err
	}
	// gen, not out: the container could have left anything in out.
	df := filepath.Join(gen, "plan.json")
	if err := os.WriteFile(df, plan, 0o600); err != nil {
		return "", nil, err
	}
	return df, extra, nil
}

// shareRead adds world read (and search, for dirs) to every regular file and
// dir under dir, so the planner's uid can read the checkout whatever hanrel's
// umask. Symlinks are skipped, and os.Root keeps the walk inside dir.
func shareRead(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		add := fs.FileMode(0o004)
		if d.IsDir() {
			add = 0o005
		}
		return root.Chmod(p, fi.Mode().Perm()|add)
	})
}

// capWriter passes the first left bytes to w and drops the rest with one
// notice. It never fails a write, so the copy from the container keeps going.
type capWriter struct {
	w    io.Writer
	left int
	cut  bool
}

func (c *capWriter) Write(p []byte) (int, error) {
	n := len(p)
	if c.left > 0 {
		k := min(n, c.left)
		_, _ = c.w.Write(p[:k])
		c.left -= k
		p = p[k:]
	}
	if len(p) > 0 && !c.cut {
		c.cut = true
		_, _ = io.WriteString(c.w, "\nhanrel: planner output truncated\n")
	}
	return n, nil
}
