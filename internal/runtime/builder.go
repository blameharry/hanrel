package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

// BuilderSpec describes a per-scope rootless BuildKit container (see
// docs/privileges.md, Build containers).
type BuilderSpec struct {
	Name       string // ^hanrel-bk[pf]?-[a-z0-9_]{1,40}$
	Image      string
	ConfigFile string            // absolute host path, bound ro at /home/user/.config/buildkit/buildkitd.toml
	SubUIDFile string            // absolute host path, bound ro at /etc/subuid
	SubGIDFile string            // absolute host path, bound ro at /etc/subgid
	Labels     map[string]string // hanrel=1 and hanrel.builder=<kind> always added
}

// BuilderLimits apply to every builder container: 2 CPUs, 2 GiB, 4096 PIDs.
var BuilderLimits = Limits{NanoCPUs: 2e9, MemoryBytes: 2 << 30, PIDs: 4096}

var builderNameRe = regexp.MustCompile(`^hanrel-bk([pf]?)-[a-z0-9_]{1,40}$`)

// builderKind maps a name's infix to its hanrel.builder label.
var builderKind = map[string]string{"": "team", "p": "preview", "f": "fork"}

const builderSpecLabel = "hanrel.builder.spec"

// StartBuilder creates s's container if missing (or if it was made from a
// different spec, such as an older image), and starts it if stopped. The
// state volume <name>-state is kept across recreations. It is idempotent.
func (r *Runtime) StartBuilder(ctx context.Context, s BuilderSpec) error {
	m := builderNameRe.FindStringSubmatch(s.Name)
	if m == nil {
		return fmt.Errorf("builder name %q must match %s", s.Name, builderNameRe)
	}
	for _, p := range []string{s.ConfigFile, s.SubUIDFile, s.SubGIDFile} {
		if !cleanAbs(p) || strings.ContainsAny(p, ",:") {
			return fmt.Errorf("builder %s: file %q must be an absolute clean path without ',' or ':'", s.Name, p)
		}
	}
	if s.Image == "" {
		return fmt.Errorf("builder %s: no image", s.Name)
	}
	cfg, hc := builderConfig(s, builderKind[m[1]])
	// The files' bytes are in the hash too: a rewritten buildkitd.toml or
	// subuid range recreates the builder.
	spec := []any{cfg, hc}
	for _, p := range []string{s.ConfigFile, s.SubUIDFile, s.SubGIDFile} {
		b, err := os.ReadFile(p) //nolint:gosec // G304: hanrel's own config files, checked above
		if err != nil {
			return fmt.Errorf("builder %s: %w", s.Name, err)
		}
		spec = append(spec, b)
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	cfg.Labels[builderSpecLabel] = hex.EncodeToString(sum[:])

	res, err := r.cli.ContainerInspect(ctx, s.Name, client.ContainerInspectOptions{})
	switch {
	case cerrdefs.IsNotFound(err):
	case err != nil:
		return fmt.Errorf("inspect builder %s: %w", s.Name, err)
	case !isBuilder(res.Container.Config):
		return fmt.Errorf("refusing to use container %s: it is not a hanrel builder", s.Name)
	case res.Container.Config.Labels[builderSpecLabel] != cfg.Labels[builderSpecLabel]:
		if _, err := r.cli.ContainerRemove(ctx, res.Container.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
			return fmt.Errorf("replace builder %s: %w", s.Name, err)
		}
	case res.Container.State != nil && res.Container.State.Running:
		return nil
	default:
		if _, err := r.cli.ContainerStart(ctx, res.Container.ID, client.ContainerStartOptions{}); err != nil {
			return fmt.Errorf("start builder %s: %w", s.Name, err)
		}
		return nil
	}

	if err := r.ensureImage(ctx, s.Image); err != nil {
		return err
	}
	if err := r.prepareState(ctx, s.Name+"-state", s.Image); err != nil {
		return fmt.Errorf("builder %s state volume: %w", s.Name, err)
	}
	created, err := r.create(ctx, client.ContainerCreateOptions{Name: s.Name, Config: cfg, HostConfig: hc})
	if err != nil {
		return fmt.Errorf("create builder %s: %w", s.Name, err)
	}
	if _, err := r.cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		r.discard(ctx, created.ID)
		return fmt.Errorf("start builder %s: %w", s.Name, err)
	}
	return nil
}

// builderConfig is Task 1's proven flag set. The approved exception, for
// this container only: no Docker seccomp profile (rootlesskit needs nested
// user namespaces and mounts), systempaths unconfined (buildkitd mounts a
// fresh /proc for each step), and no no-new-privileges (newuidmap and
// newgidmap are setuid). Never Privileged; nothing else is loosened.
func builderConfig(s BuilderSpec, kind string) (*container.Config, *container.HostConfig) {
	labels := map[string]string{}
	for k, v := range s.Labels {
		labels[k] = v
	}
	labels["hanrel"] = "1"
	labels["hanrel.builder"] = kind
	cfg := &container.Config{
		Image:  s.Image,
		User:   "1000:1000",
		Labels: labels,
		Cmd:    []string{"--addr", "unix:///run/user/1000/buildkit/buildkitd.sock", "--config", "/home/user/.config/buildkit/buildkitd.toml"},
	}
	pids := BuilderLimits.PIDs
	const tmpfs = "size=64m,mode=0700,uid=1000"
	mounts := map[string]string{"/run/user/1000": tmpfs, "/home/user/.local/tmp": tmpfs, "/tmp": tmpfs}
	for _, dir := range executorDirs {
		mounts[builderStateDir+"/"+dir] = tmpfs
	}
	hc := &container.HostConfig{
		LogConfig:     logLimit(),
		NetworkMode:   "bridge",
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled},
		CapDrop:       []string{"ALL"},
		CapAdd:        []string{"SETUID", "SETGID"},
		SecurityOpt:   []string{"seccomp=unconfined"},
		// systempaths=unconfined is CLI only; the API form is empty, non
		// nil MaskedPaths and ReadonlyPaths (nil means the daemon defaults).
		MaskedPaths:    []string{},
		ReadonlyPaths:  []string{},
		Privileged:     false,
		ReadonlyRootfs: true,
		// /tmp too: rootlesskit's child makes its bind dir under /tmp
		// whatever TMPDIR says.
		Tmpfs:     mounts,
		Resources: container.Resources{NanoCPUs: BuilderLimits.NanoCPUs, Memory: BuilderLimits.MemoryBytes, MemorySwap: BuilderLimits.MemoryBytes, PidsLimit: &pids},
		Mounts: []mount.Mount{
			{Type: mount.TypeVolume, Source: s.Name + "-state", Target: builderStateDir, VolumeOptions: &mount.VolumeOptions{NoCopy: true}},
			{Type: mount.TypeBind, Source: s.ConfigFile, Target: "/home/user/.config/buildkit/buildkitd.toml", ReadOnly: true},
			{Type: mount.TypeBind, Source: s.SubUIDFile, Target: "/etc/subuid", ReadOnly: true},
			{Type: mount.TypeBind, Source: s.SubGIDFile, Target: "/etc/subgid", ReadOnly: true},
		},
	}
	return cfg, hc
}

func isBuilder(c *container.Config) bool {
	return c != nil && c.Labels["hanrel"] == "1" && c.Labels["hanrel.builder"] != ""
}

// ensureImage pulls ref if the daemon does not have it.
func (r *Runtime) ensureImage(ctx context.Context, ref string) error {
	if _, err := r.cli.ImageInspect(ctx, ref); err == nil {
		return nil
	}
	resp, err := r.cli.ImagePull(ctx, ref, client.ImagePullOptions{})
	if err == nil {
		err = resp.Wait(ctx)
	}
	if err != nil {
		return fmt.Errorf("pull %s: %w", ref, err)
	}
	return nil
}

// builderStateDir is BuildKit's state dir, a VOLUME in the rootless image.
const builderStateDir = "/home/user/.local/share/buildkit"

// executorDirs are where BuildKit keeps the config.json of a running step,
// with the step's environment in plain text, build secrets included: one for
// each snapshotter it may pick, under builderStateDir. BuildKit removes the
// file with the step, but not after the builder was killed, so each is a tmpfs.
var executorDirs = []string{"runc-overlayfs/executor", "runc-fuse-overlayfs/executor", "runc-native/executor"}

// prepareState creates the state volume (if missing; an existing one must
// carry hanrel=1), hands it to the builder's uid 1000, and as that user makes
// executorDirs anew, without what steps left there before they were tmpfs.
// Each is a one shot container (stateHelper).
func (r *Runtime) prepareState(ctx context.Context, volume, image string) error {
	v, err := r.cli.VolumeCreate(ctx, client.VolumeCreateOptions{Name: volume, Labels: map[string]string{"hanrel": "1"}})
	if err != nil {
		return err
	}
	if v.Volume.Labels["hanrel"] != "1" {
		return fmt.Errorf("refusing to use volume %s: it lacks the label hanrel=1", volume)
	}
	if err := r.stateHelper(ctx, volume, image, "0:0", []string{"CHOWN"}, "chown", "1000:1000", builderStateDir); err != nil {
		return err
	}
	dirs := strings.Join(executorDirs, " ")
	return r.stateHelper(ctx, volume, image, "1000:1000", nil, "sh", "-c", "cd "+builderStateDir+" && rm -rf "+dirs+" && mkdir -p "+dirs)
}

// stateHelper runs cmd on a state volume: no network, CapDrop ALL plus caps, no-new-privileges,
// the default seccomp profile. The builder mounts it with NoCopy, since
// Docker's copy-up of the image's dir fails rootless (set xattr
// system.posix_acl_default: invalid argument). The helper mounts it at
// builderStateDir too: the BuildKit image declares that dir a VOLUME, and
// any other target leaves Docker an anonymous volume there to copy up into.
func (r *Runtime) stateHelper(ctx context.Context, volume, image, user string, caps []string, cmd ...string) error {
	pids := DefaultLimits.PIDs
	res, err := r.create(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image: image, User: user, Entrypoint: cmd[:1], Cmd: cmd[1:],
			Labels: map[string]string{"hanrel": "1", "hanrel.role": "once"},
		},
		HostConfig: &container.HostConfig{
			LogConfig:      logLimit(),
			NetworkMode:    "none",
			CapDrop:        []string{"ALL"},
			CapAdd:         caps,
			SecurityOpt:    []string{"no-new-privileges:true"},
			ReadonlyRootfs: true,
			Mounts:         []mount.Mount{{Type: mount.TypeVolume, Source: volume, Target: builderStateDir, VolumeOptions: &mount.VolumeOptions{NoCopy: true}}},
			Resources:      container.Resources{NanoCPUs: DefaultLimits.NanoCPUs, Memory: DefaultLimits.MemoryBytes, MemorySwap: DefaultLimits.MemoryBytes, PidsLimit: &pids},
		},
	})
	if err != nil {
		return err
	}
	defer r.discard(ctx, res.ID)
	wait := r.cli.ContainerWait(ctx, res.ID, client.ContainerWaitOptions{Condition: container.WaitConditionNextExit})
	if _, err := r.cli.ContainerStart(ctx, res.ID, client.ContainerStartOptions{}); err != nil {
		return err
	}
	select {
	case w := <-wait.Result:
		if w.Error != nil {
			return errors.New(w.Error.Message)
		}
		if w.StatusCode != 0 {
			return fmt.Errorf("%s exited %d", cmd[0], w.StatusCode)
		}
		return nil
	case err := <-wait.Error:
		return err
	}
}

// builderOf inspects name and refuses a container hanrel did not make as a
// builder. A missing container is (nil, nil).
func (r *Runtime) builderOf(ctx context.Context, name string) (*container.InspectResponse, error) {
	if !builderNameRe.MatchString(name) {
		return nil, fmt.Errorf("builder name %q must match %s", name, builderNameRe)
	}
	res, err := r.cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect builder %s: %w", name, err)
	}
	if !isBuilder(res.Container.Config) {
		return nil, fmt.Errorf("refusing to touch container %s: it is not a hanrel builder", name)
	}
	return &res.Container, nil
}

// StopBuilder stops a builder (SIGTERM, 10 s grace) and keeps it and its
// state for the next StartBuilder. A missing builder is not an error.
func (r *Runtime) StopBuilder(ctx context.Context, name string) error {
	c, err := r.builderOf(ctx, name)
	if err != nil || c == nil {
		return err
	}
	grace := 10
	if _, err := r.cli.ContainerStop(ctx, c.ID, client.ContainerStopOptions{Timeout: &grace}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("stop builder %s: %w", name, err)
	}
	return nil
}

// RemoveBuilder removes a builder's container and its <name>-state volume
// (its whole build cache). Missing ones are not an error.
func (r *Runtime) RemoveBuilder(ctx context.Context, name string) error {
	c, err := r.builderOf(ctx, name)
	if err != nil {
		return err
	}
	if c != nil {
		if _, err := r.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
			return fmt.Errorf("remove builder %s: %w", name, err)
		}
	}
	vol := name + "-state"
	v, err := r.cli.VolumeInspect(ctx, vol, client.VolumeInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect volume %s: %w", vol, err)
	}
	if v.Volume.Labels["hanrel"] != "1" {
		return fmt.Errorf("refusing to remove volume %s: it lacks the label hanrel=1", vol)
	}
	if _, err := r.cli.VolumeRemove(ctx, vol, client.VolumeRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove volume %s: %w", vol, err)
	}
	return nil
}

// Builders returns the names of the running builders of kind ("team",
// "preview", "fork"), or of every kind when kind is "".
func (r *Runtime) Builders(ctx context.Context, kind string) ([]string, error) {
	label := "hanrel.builder"
	if kind != "" {
		label += "=" + kind
	}
	res, err := r.cli.ContainerList(ctx, client.ContainerListOptions{Filters: client.Filters{}.Add("label", "hanrel=1").Add("label", label)})
	if err != nil {
		return nil, fmt.Errorf("list builders: %w", err)
	}
	var names []string
	for _, c := range res.Items {
		for _, n := range c.Names {
			if n = strings.TrimPrefix(n, "/"); builderNameRe.MatchString(n) {
				names = append(names, n)
			}
		}
	}
	return names, nil
}

// BuilderLeftovers returns the names of every builder of kind with a
// container (running or not) or a <name>-state volume. Cleanup uses it to
// find what a crash left behind.
func (r *Runtime) BuilderLeftovers(ctx context.Context, kind string) ([]string, error) {
	f := client.Filters{}.Add("label", "hanrel=1")
	cs, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: f.Add("label", "hanrel.builder="+kind)})
	if err != nil {
		return nil, fmt.Errorf("list builders: %w", err)
	}
	vs, err := r.cli.VolumeList(ctx, client.VolumeListOptions{Filters: client.Filters{}.Add("label", "hanrel=1")})
	if err != nil {
		return nil, fmt.Errorf("list volumes: %w", err)
	}
	var names []string
	add := func(n string) {
		if m := builderNameRe.FindStringSubmatch(n); m != nil && builderKind[m[1]] == kind && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	for _, c := range cs.Items {
		for _, n := range c.Names {
			add(strings.TrimPrefix(n, "/"))
		}
	}
	for _, v := range vs.Items {
		if n, ok := strings.CutSuffix(v.Name, "-state"); ok {
			add(n)
		}
	}
	return names, nil
}
