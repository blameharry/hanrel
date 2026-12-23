package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// DatabaseSpec describes a managed database container. Every field comes from
// hanrel code (Alias is a validated database name), never a user's image or
// command.
type DatabaseSpec struct {
	Name, Image string
	// User is the image's own unprivileged "uid:gid": the container never
	// runs as root and gets no capability.
	User string
	// Network is the project's bridge network, where the container answers to
	// Alias. "" is no network at all.
	Network, Alias string
	Cmd            []string // replaces the entrypoint too when Entrypoint is set
	Entrypoint     []string
	Env            []string          // K=V
	Volume         Volume            // at the image's VOLUME path, so Docker makes no anonymous volume
	Sysctls        map[string]string `json:",omitempty"`
	Scratch        string            // with no Volume: the image's VOLUME path, a small tmpfs instead
	NewVolume      bool              `json:"-"` // Volume may be created: the database has no data yet
	Tmpfs          map[string]string
	Limits         Limits
	ShmBytes       int64
	StopGrace      time.Duration
	Project        string `json:"-"` // see RunSpec.Project
}

const specLabel = "hanrel.spec"

// hash covers every field, so a changed limit or image pin recreates the
// container. The env holds the password, but a hash of 24 random bytes says
// nothing about them.
func (s DatabaseSpec) hash() (string, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// InitializedMark is an empty file at the root of a database's volume, made
// once the database has answered: proof that the volume holds real data.
const InitializedMark = ".hanrel-initialized"

const replacedMark = ".hanrel-replaced"

// RetireVolume marks a volume whose data another one has taken the place of,
// so it is never taken for the database again. Nothing else in it changes.
func (r *Runtime) RetireVolume(ctx context.Context, name string) error {
	id, err := r.helper(ctx, "none", "0:0", []string{"sh", "-c", "touch /disk/" + replacedMark + " && rm -f /disk/" + InitializedMark},
		[]mount.Mount{{Type: mount.TypeVolume, Source: name, Target: "/disk", VolumeOptions: &mount.VolumeOptions{NoCopy: true}}})
	if err != nil {
		return fmt.Errorf("retire volume %s: %w", name, err)
	}
	defer r.discard(ctx, id)
	wait := r.cli.ContainerWait(ctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case w := <-wait.Result:
		if w.Error != nil || w.StatusCode != 0 {
			return fmt.Errorf("retire volume %s: exit code %d", name, w.StatusCode)
		}
		return nil
	case err := <-wait.Error:
		return fmt.Errorf("retire volume %s: %w", name, err)
	}
}

// VolumeNames returns the names of every volume hanrel made. Unlike Volumes it
// removes nothing: a service's scratch volume has no container yet while that
// service starts, and databases look at their volumes at any time.
func (r *Runtime) VolumeNames(ctx context.Context) ([]string, error) {
	res, err := r.cli.VolumeList(ctx, client.VolumeListOptions{Filters: client.Filters{}.Add("label", "hanrel=1")})
	if err != nil {
		return nil, fmt.Errorf("list volumes: %w", err)
	}
	names := make([]string, len(res.Items))
	for i, v := range res.Items {
		names[i] = v.Name
	}
	return names, nil
}

// VolumeState is what a database's volume is known to be.
type VolumeState int

const (
	VolumeMissing     VolumeState = iota
	VolumeUnmarked                // it exists, without proof that it holds a database's data
	VolumeInitialized             // it carries InitializedMark
	VolumeReplaced                // it held a database's data until a restore moved that to another
)

// InspectVolume looks for InitializedMark in volume name, on a read only mount.
func (r *Runtime) InspectVolume(ctx context.Context, name string) (VolumeState, error) {
	all, err := r.InspectVolumes(ctx, []string{name})
	return all[name], err
}

// InspectVolumes does that for several volumes, in one helper container.
func (r *Runtime) InspectVolumes(ctx context.Context, names []string) (map[string]VolumeState, error) {
	out := map[string]VolumeState{}
	var there []string
	var mounts []mount.Mount
	for _, name := range names {
		if ok, err := r.VolumeExists(ctx, name); err != nil {
			return nil, err
		} else if !ok { // mounting it would make it
			out[name] = VolumeMissing
			continue
		}
		mounts = append(mounts, mount.Mount{Type: mount.TypeVolume, Source: name, Target: fmt.Sprintf("/disk/%d", len(there)), ReadOnly: true, VolumeOptions: &mount.VolumeOptions{NoCopy: true}})
		there = append(there, name)
	}
	if len(there) == 0 {
		return out, nil
	}
	fail := func(err error) (map[string]VolumeState, error) {
		return nil, fmt.Errorf("look into volumes %s: %w", strings.Join(there, ", "), err)
	}
	id, err := r.helper(ctx, "none", "0:0", []string{"sleep", "60"}, mounts)
	if err != nil {
		return fail(err)
	}
	defer r.discard(ctx, id)
	var text strings.Builder
	if err := r.Exec(ctx, id, ExecSpec{Cmd: []string{"sh", "-c", `i=0; while [ -d /disk/$i ]; do
  if [ -e /disk/$i/` + InitializedMark + ` ]; then echo initialized; elif [ -e /disk/$i/` + replacedMark + ` ]; then echo replaced; else echo unmarked; fi
  i=$((i+1)); done`}, Stdout: &text}); err != nil {
		return fail(err)
	}
	states := strings.Fields(text.String())
	if len(states) != len(there) {
		return fail(fmt.Errorf("%d answers", len(states)))
	}
	for i, name := range there {
		state, ok := map[string]VolumeState{"initialized": VolumeInitialized, "replaced": VolumeReplaced, "unmarked": VolumeUnmarked}[states[i]]
		if !ok {
			return fail(errors.New("an unknown answer"))
		}
		out[name] = state
	}
	return out, nil
}

// ErrVolumeMissing means a database's volume is gone. Starting it anyway would
// pass off an empty database for the one that was there.
var ErrVolumeMissing = errors.New("the volume with the database's data is missing")

// ErrStillRunning wraps why a database that runs could not be changed. It goes
// on running as it was.
type ErrStillRunning struct{ Err error }

func (e *ErrStillRunning) Error() string { return e.Err.Error() }
func (e *ErrStillRunning) Unwrap() error { return e.Err }

// StartDatabase makes container s.Name run as s says. One that already does is
// left alone; one with another spec is stopped (with its grace) and replaced,
// so two containers never share the volume. Whatever can fail without
// stopping it, the image pull above all, comes first: then the error is an
// ErrStillRunning. The volume must exist unless s.NewVolume. No port is
// published.
func (r *Runtime) StartDatabase(ctx context.Context, s DatabaseSpec) error {
	if s.Limits.NanoCPUs <= 0 || s.Limits.MemoryBytes <= 0 || s.Limits.PIDs <= 0 {
		return errors.New("limits must all be positive")
	}
	if uid, _, _ := strings.Cut(s.User, ":"); uid == "" || uid == "0" || uid == "root" {
		return errors.New("a database never runs as root")
	}
	hash, err := s.hash()
	if err != nil {
		return err
	}
	exists, running := false, false
	res, err := r.cli.ContainerInspect(ctx, s.Name, client.ContainerInspectOptions{})
	switch {
	case cerrdefs.IsNotFound(err):
	case err != nil:
		return fmt.Errorf("inspect container: %w", err)
	default:
		c := res.Container
		exists, running = true, c.State != nil && c.State.Running && !c.State.Restarting
		if running && c.Config != nil && c.Config.Labels["hanrel"] == "1" && c.Config.Labels[specLabel] == hash {
			if !c.State.Paused {
				return nil
			}
			if _, err := r.cli.ContainerUnpause(ctx, s.Name, client.ContainerUnpauseOptions{}); err == nil {
				return nil
			}
		}
	}
	mode, nc, err := r.prepareDatabase(ctx, s)
	if err != nil {
		if running {
			return &ErrStillRunning{err}
		}
		return err
	}
	if exists {
		if err := r.Stop(ctx, s.Name); err != nil { // refuses a container that is not hanrel's
			return err
		}
	}
	// A tmpfs on the image's VOLUME path keeps Docker from adding a volume there.
	data := mount.Mount{Type: mount.TypeTmpfs, Target: s.Scratch, TmpfsOptions: &mount.TmpfsOptions{SizeBytes: 1 << 20, Mode: 0o1777}}
	if s.Volume.Name != "" {
		if err := r.ensureVolume(ctx, s.Volume.Name, s.Project, nil); err != nil {
			return err
		}
		if err := r.volumeFree(ctx, s.Volume.Name); err != nil { // two servers would corrupt the data
			return err
		}
		data = mount.Mount{Type: mount.TypeVolume, Source: s.Volume.Name, Target: s.Volume.Path, VolumeOptions: &mount.VolumeOptions{NoCopy: true}}
	}
	pids, grace := s.Limits.PIDs, int(s.StopGrace.Seconds())
	created, err := r.create(ctx, client.ContainerCreateOptions{
		Name: s.Name,
		Config: &container.Config{
			Image: s.Image, User: s.User, Entrypoint: s.Entrypoint, Cmd: s.Cmd, Env: slices.Clone(s.Env), StopTimeout: &grace,
			Labels: map[string]string{"hanrel": "1", "hanrel.role": "database", specLabel: hash},
		},
		HostConfig: &container.HostConfig{
			LogConfig:      logLimit(),
			NetworkMode:    mode,
			RestartPolicy:  container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges:true"}, // daemon default seccomp
			ReadonlyRootfs: true,
			Tmpfs:          s.Tmpfs,
			ShmSize:        s.ShmBytes,
			Sysctls:        s.Sysctls,
			Runtime:        r.OCIRuntime(),
			Mounts:         []mount.Mount{data},
			Resources:      container.Resources{NanoCPUs: s.Limits.NanoCPUs, Memory: s.Limits.MemoryBytes, MemorySwap: s.Limits.MemoryBytes, PidsLimit: &pids},
		},
		NetworkingConfig: nc,
	})
	if err != nil {
		return fmt.Errorf("create container: %w", err)
	}
	if _, err := r.cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		r.discard(ctx, created.ID)
		return fmt.Errorf("start container: %w", err)
	}
	return nil
}

// prepareDatabase does what needs no stopped container: it checks the network
// and the volume, and pulls the images.
func (r *Runtime) prepareDatabase(ctx context.Context, s DatabaseSpec) (container.NetworkMode, *network.NetworkingConfig, error) {
	mode := container.NetworkMode("none")
	var nc *network.NetworkingConfig
	if s.Network != "" {
		if err := r.checkBridge(ctx, s.Network); err != nil {
			return "", nil, fmt.Errorf("network: %w", err)
		}
		mode = container.NetworkMode(s.Network)
		nc = &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{s.Network: {Aliases: []string{s.Alias}}}}
	}
	if s.Volume.Name != "" && !s.NewVolume {
		if ok, err := r.VolumeExists(ctx, s.Volume.Name); err != nil {
			return "", nil, fmt.Errorf("inspect volume %s: %w", s.Volume.Name, err)
		} else if !ok {
			return "", nil, fmt.Errorf("%w: %s", ErrVolumeMissing, s.Volume.Name)
		}
	}
	if err := r.ensureImage(ctx, helperImage); err != nil { // ensureVolume runs it, after the old server stopped
		return "", nil, err
	}
	return mode, nc, r.ensureImage(ctx, s.Image)
}

// ExecSpec is a command hanrel runs in one of its database containers, as the
// container's user. Secrets go in Env or Stdin, never in Cmd: an argv shows in
// the host's process list.
type ExecSpec struct {
	Cmd    []string
	Env    []string
	Stdin  io.Reader // nil is an empty stdin
	Stdout io.Writer // nil discards it
}

// ErrExec is a command that ran and failed. Its text never holds Stderr: a
// database's client quotes the rows it failed on.
type ErrExec struct {
	Code   int
	Stderr string
}

func (e *ErrExec) Error() string {
	return fmt.Sprintf("exit code %d", e.Code)
}

// Exec runs s in container name to its end. When ctx ends it returns at once,
// closing the command's streams.
// ponytail: Docker cannot kill an exec, so a command that never reads or writes
// again outlives ctx until its container stops.
func (r *Runtime) Exec(ctx context.Context, name string, s ExecSpec) error {
	e, err := r.cli.ExecCreate(ctx, name, client.ExecCreateOptions{Cmd: s.Cmd, Env: s.Env, AttachStdin: true, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return fmt.Errorf("exec: %w", err)
	}
	att, err := r.cli.ExecAttach(ctx, e.ID, client.ExecAttachOptions{})
	if err != nil {
		return fmt.Errorf("exec: %w", err)
	}
	defer att.Close()
	defer context.AfterFunc(ctx, att.Close)()

	sent := make(chan error, 1)
	go func() {
		var err error
		if s.Stdin != nil {
			_, err = io.Copy(att.Conn, s.Stdin)
		}
		sent <- errors.Join(err, att.CloseWrite())
	}()
	out := s.Stdout
	if out == nil {
		out = io.Discard
	}
	stderr := &tail{max: 4 << 10}
	_, err = stdcopy.StdCopy(out, stderr, att.Reader)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("exec output: %w", err)
	}
	for {
		res, err := r.cli.ExecInspect(ctx, e.ID, client.ExecInspectOptions{})
		if err != nil {
			return fmt.Errorf("exec: %w", err)
		}
		if res.Running { // the streams close a moment before the exit code is known
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(20 * time.Millisecond):
			}
			continue
		}
		if res.ExitCode != 0 {
			return &ErrExec{Code: res.ExitCode, Stderr: stderr.String()}
		}
		break
	}
	// The command succeeded, but a stdin that failed to read was cut short,
	// and the command may have taken that for the end.
	if s.Stdin == nil {
		return nil
	}
	select {
	case err := <-sent:
		if err != nil {
			return fmt.Errorf("exec input: %w", err)
		}
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// tail keeps the last max bytes written to it.
type tail struct {
	bytes.Buffer
	max int
}

func (t *tail) Write(p []byte) (int, error) {
	n, _ := t.Buffer.Write(p) // never fails
	if over := t.Len() - t.max; over > 0 {
		t.Next(over)
	}
	return n, nil
}
