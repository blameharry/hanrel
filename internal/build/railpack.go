package build

import (
	"bytes"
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
	"regexp"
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

// imageIDRe is what buildx writes to --iidfile.
var imageIDRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ensurePlanner builds the planner image once per process and returns its
// image ID, which the planner then runs by. The tag is computable from the
// public Dockerfile, so an image found under it is never trusted: the first
// Railpack build after a start rebuilds it (from BuildKit's cache, so it is
// quick once the base layers are there) and records the ID buildx reports.
func (b *Builder) ensurePlanner(ctx context.Context, log io.Writer) (string, error) {
	b.plannerMu.Lock()
	defer b.plannerMu.Unlock()
	if b.plannerID != "" {
		return b.plannerID, nil
	}
	_, _ = fmt.Fprintf(log, "hanrel: building the railpack planner image %s\n", plannerTag())
	dir, err := b.mkTemp("hanrel-planner-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	df, iid := filepath.Join(dir, "Dockerfile"), filepath.Join(dir, "iid")
	if err := os.WriteFile(df, plannerDockerfile, 0o600); err != nil {
		return "", err
	}
	// The context is an empty subdir: the Dockerfile copies nothing from it.
	ctxDir := filepath.Join(dir, "ctx")
	if err := os.Mkdir(ctxDir, 0o700); err != nil {
		return "", err
	}
	if err := buildx(ctx, log, buildxArgs(plannerTag(), df, ctxDir, nil, "--iidfile", iid)); err != nil {
		return "", fmt.Errorf("railpack planner image: %w", err)
	}
	id, err := os.ReadFile(iid) //nolint:gosec // G304: hanrel's own temp dir.
	if err != nil {
		return "", fmt.Errorf("railpack planner image id: %w", err)
	}
	if !imageIDRe.Match(bytes.TrimSpace(id)) {
		return "", fmt.Errorf("railpack planner image id: unexpected %q", bytes.TrimSpace(id))
	}
	b.plannerID = string(bytes.TrimSpace(id))
	return b.plannerID, nil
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
func plannerSpec(image, src, out string) runtime.OnceSpec {
	return runtime.OnceSpec{
		Image:          image,
		Cmd:            []string{"prepare", "/src", "--plan-out", "/out/plan.json", "--info-out", "/out/info.json"},
		Binds:          []string{src + ":/src:ro", out + ":/out:rw"},
		Env:            []string{"HOME=/root"},
		Network:        "bridge",
		WritableRootfs: true,
	}
}

// errPlannerTimeout is the cause when the planner's own 2 minute limit ends
// it, as opposed to the caller's context (deploy timeout, shutdown).
var errPlannerTimeout = fmt.Errorf("railpack prepare: timed out after %s", plannerTimeout)

// prepare runs railpack prepare on src in the planner container and returns
// plan.json. out must be a fresh dir the container uid can write.
func (b *Builder) prepare(ctx context.Context, image, src, out string, log io.Writer) ([]byte, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, plannerTimeout, errPlannerTimeout)
	defer cancel()
	// The planner prints attacker-influenced output: cap what reaches the log.
	code, err := b.Runtime.RunOnce(ctx, plannerSpec(image, src, out), &capWriter{w: log, left: maxPlannerLog})
	if cerr := plannerCtxErr(ctx); cerr != nil {
		return nil, cerr
	}
	if err != nil {
		return nil, fmt.Errorf("railpack prepare: %w", err)
	}
	return planFromOut(out, code)
}

// plannerCtxErr says why ctx ended: the planner's own limit, or the caller's
// context (whose cause is kept, so deploy can report its own timeout).
func plannerCtxErr(ctx context.Context) error {
	if ctx.Err() == nil {
		return nil
	}
	cause := context.Cause(ctx)
	if errors.Is(cause, errPlannerTimeout) {
		return errPlannerTimeout
	}
	return fmt.Errorf("railpack prepare: %w", cause)
}

// planFromOut turns the planner's exit code and out dir into a plan or an
// error. The container wrote out, so files are read with readCapped: regular
// files only (never a symlink to a hanrel file), size-capped.
func planFromOut(out string, code int) ([]byte, error) {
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

// postProcess rewrites a railpack plan for hanrel, keeping every unknown field.
// The frontend decodes the plan with encoding/json, which matches object keys
// to struct fields case-insensitively (the same folding as strings.EqualFold),
// so every key hanrel reads or writes is found with field: renamed to its
// canonical spelling, and refused when two keys fold to the same field.
//   - every image field (step and deploy layers, copy commands) naming a
//     railpack image is replaced by its digest pin in railpackImages, or the
//     plan is refused; other images pass through (a repo railpack.json has the
//     same power as a repo Dockerfile). Map values that happen to be keyed
//     "image" (variables, assets, caches) are data, not images;
//   - secrets are [] at the top level and in every step, whatever the plan
//     or a repo railpack.json says: Railpack builds get no project env (owner
//     ruling; the frontend would hand every secret to every step, dependency
//     install included). Env vars reach the running app only;
//   - every step gets HANREL_CACHE_KEY=<cacheKey> in its variables: the
//     frontend's cache-key only names cache mounts, and BuildKit's layer key
//     ignores mount ids, so without it two projects with identical inputs
//     would share layers (cross-tenant poisoning). cacheKey is deploy's
//     per-project HMAC, not a secret; no user key is ever added to variables;
//   - .git is excluded from the build context.
func postProcess(plan []byte, cacheKey string) ([]byte, error) {
	if !cacheKeyRe.MatchString(cacheKey) {
		return nil, fmt.Errorf("%w: cache key: must match [a-z0-9_-]{1,64}", validate.ErrInvalid)
	}
	var m map[string]any
	if err := json.Unmarshal(plan, &m); err != nil {
		return nil, fmt.Errorf("railpack plan: %w", err)
	}
	top, err := fields(m, "steps", "secrets", "exclude", "deploy")
	if err != nil {
		return nil, err
	}
	m["secrets"] = []any{}

	steps, err := list(top["steps"], "steps")
	if err != nil {
		return nil, err
	}
	for _, s := range steps {
		step, ok := s.(map[string]any)
		if !ok {
			return nil, errors.New("railpack plan: step is not an object")
		}
		f, err := fields(step, "inputs", "secrets", "variables", "commands")
		if err != nil {
			return nil, err
		}
		if err := pinLayers(f["inputs"], "step inputs"); err != nil {
			return nil, err
		}
		cmds, err := list(f["commands"], "step commands")
		if err != nil {
			return nil, err
		}
		for _, c := range cmds {
			if obj, ok := c.(map[string]any); ok { // strings are commands with no image
				if err := pinImage(obj); err != nil {
					return nil, err
				}
			}
		}
		vars, ok := f["variables"].(map[string]any)
		if f["variables"] != nil && !ok {
			return nil, errors.New("railpack plan: step variables is not an object")
		}
		if vars == nil {
			vars = map[string]any{}
		}
		vars["HANREL_CACHE_KEY"] = cacheKey
		step["variables"] = vars
		step["secrets"] = []any{}
	}

	if top["deploy"] != nil {
		deploy, ok := top["deploy"].(map[string]any)
		if !ok {
			return nil, errors.New("railpack plan: deploy is not an object")
		}
		f, err := fields(deploy, "base", "inputs")
		if err != nil {
			return nil, err
		}
		if f["base"] != nil {
			if err := pinLayers([]any{f["base"]}, "deploy base"); err != nil {
				return nil, err
			}
		}
		if err := pinLayers(f["inputs"], "deploy inputs"); err != nil {
			return nil, err
		}
	}
	exclude, err := list(top["exclude"], "exclude")
	if err != nil {
		return nil, err
	}
	m["exclude"] = append(exclude, ".git")
	return json.Marshal(m)
}

// fields finds each name in obj the way encoding/json matches a struct field
// (strings.EqualFold), renames the key to name and returns the values. Two
// keys folding to one name are refused: which one the frontend used would
// depend on their order in the file.
func fields(obj map[string]any, names ...string) (map[string]any, error) {
	out := make(map[string]any, len(names))
	for _, name := range names {
		var found []string
		for k := range obj {
			if strings.EqualFold(k, name) {
				found = append(found, k)
			}
		}
		if len(found) > 1 {
			return nil, fmt.Errorf("railpack plan: duplicate key %q (%s)", name, strings.Join(slices.Sorted(slices.Values(found)), ", "))
		}
		if len(found) == 1 {
			v := obj[found[0]]
			delete(obj, found[0])
			obj[name] = v
			out[name] = v
		}
	}
	return out, nil
}

// list returns v as a JSON array; absent (nil) is empty.
func list(v any, what string) ([]any, error) {
	l, ok := v.([]any)
	if v != nil && !ok {
		return nil, fmt.Errorf("railpack plan: %s is not a list", what)
	}
	return l, nil
}

// pinLayers pins the image of every layer object in v.
func pinLayers(v any, what string) error {
	layers, err := list(v, what)
	if err != nil {
		return err
	}
	for _, l := range layers {
		obj, ok := l.(map[string]any)
		if !ok {
			return fmt.Errorf("railpack plan: %s entry is not an object", what)
		}
		if err := pinImage(obj); err != nil {
			return err
		}
	}
	return nil
}

// pinImage replaces obj's image field, if it names a railpack image, with
// its digest pin, or refuses an image hanrel has no digest for.
func pinImage(obj map[string]any) error {
	f, err := fields(obj, "image")
	if err != nil || f["image"] == nil {
		return err
	}
	img, ok := f["image"].(string)
	if !ok {
		return errors.New("railpack plan: image is not a string")
	}
	if strings.HasPrefix(img, railpackPrefix) {
		ref, known := railpackImages[img]
		if !known {
			return fmt.Errorf("railpack image %s has no recorded digest (pins.go)", img)
		}
		obj["image"] = ref
	}
	return nil
}

// railpackArgs are the extra buildx args for a plan: the frontend pinned by
// digest and the per-project cache key. No secrets-hash (no env reaches a
// Railpack build) and never github-token (the frontend exposes it to the build).
func railpackArgs(r Request) []string {
	return []string{
		"--build-arg", "BUILDKIT_SYNTAX=" + railpackFrontend,
		"--build-arg", "cache-key=" + r.CacheKey,
	}
}

// planRailpack plans src in the planner container and writes the processed
// plan to gen/plan.json. src and out are inside hanrel's 0700 build temp dir;
// the planner runs as uid 65532 (a subuid on the host under rootless), so src
// is made world readable and out world writable. Nothing outside the temp
// dir can reach either.
func (b *Builder) planRailpack(ctx context.Context, tmp, src string, r Request, log io.Writer) (string, []string, error) {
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
	image, err := b.ensurePlanner(ctx, log)
	if err != nil {
		return "", nil, err
	}
	plan, err := b.prepare(ctx, image, src, out, log)
	if err != nil {
		return "", nil, err
	}
	if plan, err = postProcess(plan, r.CacheKey); err != nil {
		return "", nil, err
	}
	// gen, not out: the container could have left anything in out.
	df := filepath.Join(gen, "plan.json")
	if err := os.WriteFile(df, plan, 0o600); err != nil {
		return "", nil, err
	}
	return df, railpackArgs(r), nil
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
