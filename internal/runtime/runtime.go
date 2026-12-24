// Package runtime is the only package that talks to Docker. Every user
// container it starts is hardened: all capabilities dropped (with a small
// allowlist that can be added back), no-new-privileges, the daemon's default
// seccomp profile, CPU, memory and PID limits, a bridge network, no mounts
// but its service's own named volumes (a disk, a Next.js cache) and scratch
// volumes for the image's VOLUMEs, and a port published on loopback only. The
// per-team BuildKit containers (builder.go) are the one documented exception.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"

	"github.com/blameharry/hanrel/internal/validate"
)

// Limits are per container resource limits. Every field must be positive.
type Limits struct{ NanoCPUs, MemoryBytes, PIDs int64 }

// DefaultLimits apply when RunSpec.Limits is nil: 1 CPU, 1 GiB, 512 PIDs.
var DefaultLimits = Limits{NanoCPUs: 1e9, MemoryBytes: 1 << 30, PIDs: 512}

// RunSpec describes a container to start.
type RunSpec struct {
	Name, Image, Network string
	// Entrypoint, when set, replaces the image's entrypoint and command.
	Entrypoint []string
	Cmd        []string
	Env        map[string]string
	Port       int
	Labels     map[string]string
	Limits     *Limits
	CapAdd     []string
	// Aliases are extra DNS names of the container on Network.
	Aliases []string
	// StopGrace is how long Stop waits after SIGTERM; 0 is 10 s.
	StopGrace time.Duration
	// Volume, when set, is created if missing and mounted read write.
	Volume *Volume
	// CacheVolume is the service's Next.js cache volume, created and mounted
	// only if the image asks for one (NextCacheLabel).
	CacheVolume string
	// Project labels the volumes this makes, so that they can be told apart
	// even when no database knows them (see internal/serve/orphans.go).
	Project string
	// Routed reports whether a host is still routed to a loopback address: then
	// no new container gets it, or it would answer for the one that had it. nil
	// is never.
	Routed func(addr string) bool
}

// Container is a started container. Addr is "127.0.0.1:<host port>", or ""
// when the spec published no port.
type Container struct{ ID, Addr string }

// allowedCaps is the only set of capabilities RunSpec.CapAdd may contain.
var allowedCaps = []string{"CHOWN", "SETUID", "SETGID", "FOWNER", "DAC_OVERRIDE"}

// Runtime wraps a Docker client.
type Runtime struct {
	// Install labels every container and volume hanrel makes with the hanrel
	// they belong to; "" leaves the label out. Spent reports whether the scratch
	// volumes a container called name left may go; nil is always. Set both
	// before use.
	Install string
	Spent   func(name string) (bool, error)

	cli  *client.Client
	info system.Info

	mu    sync.Mutex
	addrs map[string]string // published addr to container ID, for WaitHealthy
}

// New connects to the daemon named by DOCKER_HOST (or the default socket)
// and reads its info once.
func New(ctx context.Context) (*Runtime, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	res, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		_ = cli.Close()
		return nil, fmt.Errorf("docker info: %w", err)
	}
	return &Runtime{cli: cli, info: res.Info, addrs: map[string]string{}}, nil
}

// OCIRuntime returns "crun" when the daemon has it registered, else "" (the
// daemon default).
func (r *Runtime) OCIRuntime() string {
	if _, ok := r.info.Runtimes["crun"]; ok {
		return "crun"
	}
	return ""
}

// Rootless reports whether the daemon runs in rootless mode.
func (r *Runtime) Rootless() bool {
	return slices.ContainsFunc(r.info.SecurityOptions, func(o string) bool {
		return strings.Contains(o, "name=rootless")
	})
}

// SeccompProfile returns the daemon's default seccomp profile ("builtin",
// "unconfined", or a path), or "" if the daemon has no seccomp support.
func (r *Runtime) SeccompProfile() string {
	for _, o := range r.info.SecurityOptions {
		fields := strings.Split(o, ",")
		if !slices.Contains(fields, "name=seccomp") {
			continue
		}
		for _, f := range fields {
			if p, ok := strings.CutPrefix(f, "profile="); ok {
				return p
			}
		}
	}
	return ""
}

// EnsureNetwork creates a bridge network with this name if it does not exist.
// An existing network with another driver is an error.
func (r *Runtime) EnsureNetwork(ctx context.Context, name string) error {
	err := r.checkBridge(ctx, name)
	if !cerrdefs.IsNotFound(err) {
		return err
	}
	_, err = r.cli.NetworkCreate(ctx, name, client.NetworkCreateOptions{
		Driver: "bridge",
		Labels: map[string]string{"hanrel": "1"},
	})
	if cerrdefs.IsConflict(err) {
		return r.checkBridge(ctx, name)
	}
	if err != nil {
		return fmt.Errorf("create network %s: %w", name, err)
	}
	return nil
}

// RemoveNetwork removes a bridge network hanrel made once no container is on
// it; one still in use, or missing, is left alone without an error.
func (r *Runtime) RemoveNetwork(ctx context.Context, name string) error {
	res, err := r.cli.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect network %s: %w", name, err)
	}
	if res.Network.Labels["hanrel"] != "1" {
		return fmt.Errorf("refusing to remove network %s: it lacks the label hanrel=1", name)
	}
	if len(res.Network.Containers) > 0 {
		return nil
	}
	if _, err := r.cli.NetworkRemove(ctx, name, client.NetworkRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove network %s: %w", name, err)
	}
	return nil
}

// BridgeName returns the host interface of a bridge network: br- and the
// first 12 hex of its ID (hanrel never sets a custom bridge name). A missing
// network returns Docker's not found error.
func (r *Runtime) BridgeName(ctx context.Context, network string) (string, error) {
	res, err := r.cli.NetworkInspect(ctx, network, client.NetworkInspectOptions{})
	if err != nil {
		return "", err
	}
	if len(res.Network.ID) < 12 {
		return "", fmt.Errorf("network %s has a short ID %q", network, res.Network.ID)
	}
	return "br-" + res.Network.ID[:12], nil
}

// checkBridge returns nil if the network exists and uses the bridge driver.
func (r *Runtime) checkBridge(ctx context.Context, name string) error {
	res, err := r.cli.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err != nil {
		return err
	}
	if res.Network.Driver != "bridge" {
		return fmt.Errorf("network %s uses driver %q, want bridge", name, res.Network.Driver)
	}
	return nil
}

// userContainer checks s and returns the hardened config every user container
// gets, long running or one shot, with no published port. It creates the
// volume s names if it is missing, and a scratch volume for each of the
// image's VOLUMEs, which the caller drops (dropScratch) with the container.
func (r *Runtime) userContainer(ctx context.Context, s RunSpec) (*container.Config, *container.HostConfig, *network.NetworkingConfig, error) {
	for _, c := range s.CapAdd {
		if !slices.Contains(allowedCaps, c) {
			return nil, nil, nil, fmt.Errorf("capability %q is not allowed", c)
		}
	}
	lim := DefaultLimits
	if s.Limits != nil {
		lim = *s.Limits
	}
	if lim.NanoCPUs <= 0 || lim.MemoryBytes <= 0 || lim.PIDs <= 0 {
		return nil, nil, nil, errors.New("limits must all be positive")
	}
	if s.Port < 0 || s.Port > 65535 {
		return nil, nil, nil, fmt.Errorf("port %d out of range", s.Port)
	}
	if s.Volume != nil {
		if err := validate.MountPath(s.Volume.Path); err != nil {
			return nil, nil, nil, err
		}
	}
	netName := s.Network
	if netName == "" {
		netName = "bridge"
	}
	// Refuses host, none and container:<id> modes: only bridge networks pass.
	if err := r.checkBridge(ctx, netName); err != nil {
		return nil, nil, nil, fmt.Errorf("network: %w", err)
	}
	if s.Volume != nil {
		if err := r.volumeFree(ctx, s.Volume.Name); err != nil {
			return nil, nil, nil, err
		}
		if err := r.ensureVolume(ctx, s.Volume.Name, s.Project, nil); err != nil {
			return nil, nil, nil, err
		}
	}
	cache, err := r.nextCache(ctx, s)
	if err != nil {
		return nil, nil, nil, err
	}
	scratch, err := r.scratchVolumes(ctx, s.Name, s.Image, s.Project, s.Volume)
	if err != nil {
		r.dropScratch(ctx, s.Name, scratch)
		return nil, nil, nil, err
	}

	labels := map[string]string{}
	for k, v := range s.Labels {
		labels[k] = v
	}
	labels["hanrel"] = "1"
	env := make([]string, 0, len(s.Env))
	for k, v := range s.Env {
		env = append(env, k+"="+v)
	}
	slices.Sort(env)

	if len(s.Entrypoint) == 0 {
		s.Entrypoint = nil // an empty, non nil one makes Docker drop the image's entrypoint
	}
	cfg := &container.Config{Image: s.Image, Entrypoint: s.Entrypoint, Cmd: s.Cmd, Env: env, Labels: labels}
	if s.StopGrace > 0 {
		secs := int(s.StopGrace.Seconds())
		cfg.StopTimeout = &secs
	}
	pids := lim.PIDs
	hc := &container.HostConfig{
		LogConfig:      logLimit(),
		NetworkMode:    container.NetworkMode(netName),
		RestartPolicy:  container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
		CapDrop:        []string{"ALL"},
		CapAdd:         s.CapAdd,
		SecurityOpt:    []string{"no-new-privileges:true"}, // no seccomp entry: the daemon default profile applies
		Privileged:     false,
		ReadonlyRootfs: false,
		Runtime:        r.OCIRuntime(),
		// MemorySwap equal to Memory makes the memory cap hard (no extra swap).
		Resources: container.Resources{NanoCPUs: lim.NanoCPUs, Memory: lim.MemoryBytes, MemorySwap: lim.MemoryBytes, PidsLimit: &pids},
	}
	if s.Volume != nil {
		// NoCopy: a disk starts empty, whatever the image has at that path.
		hc.Mounts = []mount.Mount{{Type: mount.TypeVolume, Source: s.Volume.Name, Target: s.Volume.Path, VolumeOptions: &mount.VolumeOptions{NoCopy: true}}}
	}
	hc.Mounts = append(hc.Mounts, scratch...)
	if cache != nil {
		hc.Mounts = append(hc.Mounts, *cache)
		cfg.Env = append(cfg.Env, nextCacheEnv)
	}
	var nc *network.NetworkingConfig
	if len(s.Aliases) > 0 {
		nc = &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{netName: {Aliases: s.Aliases}}}
	}
	return cfg, hc, nc, nil
}

// Run creates and starts a hardened container. One that has died already by
// the time Run returns is no error: its health check fails. Run never leaves a
// container behind on any error path.
func (r *Runtime) Run(ctx context.Context, s RunSpec) (c Container, err error) {
	cfg, hc, nc, err := r.userContainer(ctx, s)
	if err != nil {
		return Container{}, err
	}
	defer func() {
		if err != nil {
			r.dropScratch(ctx, s.Name, hc.Mounts)
		}
	}()
	var port network.Port
	if s.Port > 0 {
		if port, err = network.ParsePort(strconv.Itoa(s.Port) + "/tcp"); err != nil {
			return Container{}, err
		}
		cfg.ExposedPorts = network.PortSet{port: {}}
		// ponytail: loopback publish works rootless and on Docker Desktop; on
		// Linux, bridge IPs would save the NAT hop if proxy benchmarks say it matters.
	}

	// The host port is picked here and published explicitly: with HostPort
	// "0" Docker picks a new ephemeral port on every restart, and the router
	// would keep pointing at the old one. Another process can take the port
	// between the pick and the start, so a port clash is retried.
	var id string
	for attempt := 1; ; attempt++ {
		if s.Port > 0 {
			hp, err := freePort()
			for tries := 0; err == nil && tries < 100 && s.Routed != nil && s.Routed("127.0.0.1:"+strconv.Itoa(hp)); tries++ {
				hp, err = freePort()
			}
			if err != nil {
				return Container{}, err
			}
			hc.PortBindings = network.PortMap{port: {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: strconv.Itoa(hp)}}}
		}
		res, err := r.create(ctx, client.ContainerCreateOptions{Name: s.Name, Config: cfg, HostConfig: hc, NetworkingConfig: nc})
		if err != nil {
			return Container{}, fmt.Errorf("create container: %w", err)
		}
		id = res.ID
		if _, err = r.cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err == nil {
			break
		}
		r.discard(ctx, id)
		if s.Port == 0 || attempt == 5 || !portClash(err) {
			return Container{}, startError(err)
		}
	}
	if s.Port == 0 {
		return Container{ID: id}, nil
	}
	got, _, err := r.Inspect(ctx, id)
	if err != nil {
		r.discard(ctx, id)
		return Container{}, err
	}
	if got.Addr == "" {
		// It exited already. The caller's health check says so, while the
		// container and its output are still there to tell why.
		b := hc.PortBindings[port][0]
		got.Addr = net.JoinHostPort(b.HostIP.String(), b.HostPort)
	}
	r.mu.Lock()
	r.addrs[got.Addr] = id
	r.mu.Unlock()
	return got, nil
}

// unpackRace matches one containerd error. Unpacking an image finds a layer
// another image has unpacked, and garbage collection removes it, with that
// image, before the next layer is put on top. dockerd does not fail a docker
// load for it; the image is then unpacked when a container is created, and
// BuildKit's own exporter in dockerd fails the build. Trying again unpacks what
// is missing.
var unpackRace = regexp.MustCompile(`failed to prepare extraction snapshot .*parent snapshot sha256:[0-9a-f]{64} does not exist: not found`)

// ErrUnpackRace is what a deploy reports when that happened twice in a row.
var ErrUnpackRace = errors.New("Docker removed a layer this image needs while unpacking it, twice in a row; deploy again") //nolint:staticcheck // ST1005: Docker is a name

// IsUnpackRace reports whether msg, an error of the daemon, is that error.
func IsUnpackRace(msg string) bool { return unpackRace.MatchString(msg) }

// create is ContainerCreate, tried once more after an unpack race.
func (r *Runtime) create(ctx context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	if r.Install != "" {
		o.Config.Labels[InstallLabel] = r.Install // every caller sets hanrel=1, so there is a map
	}
	return onceMore(func() (client.ContainerCreateResult, error) { return r.cli.ContainerCreate(ctx, o) },
		func() { r.dropCreated(ctx, o.Name) })
}

// dropCreated removes the container a failed create may have left under name,
// so that the name is free. One that ever ran, or is not hanrel's, stays.
func (r *Runtime) dropCreated(ctx context.Context, name string) {
	if name == "" {
		return
	}
	res, err := r.cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		return // there is none: dockerd cleaned up itself
	}
	c := res.Container
	if c.Config != nil && c.Config.Labels["hanrel"] == "1" && c.State != nil && c.State.Status == container.StateCreated {
		r.discard(ctx, c.ID)
	}
}

// onceMore calls f, and after an unpack race between and then f again.
func onceMore[T any](f func() (T, error), between func()) (T, error) {
	v, err := f()
	if err != nil && IsUnpackRace(err.Error()) {
		slog.Warn("unpack race: a layer was removed while an image was unpacked, trying again", "for", "container create", "err", err)
		between()
		if v, err = f(); err != nil && IsUnpackRace(err.Error()) {
			err = fmt.Errorf("%w (%w)", ErrUnpackRace, err)
		}
	}
	return v, err
}

// freePort returns a loopback TCP port that was free a moment ago.
func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("pick host port: %w", err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// portClash reports whether a start failed because the host port was taken.
func portClash(err error) bool {
	m := err.Error()
	return strings.Contains(m, "port is already allocated") || strings.Contains(m, "address already in use")
}

// discard force removes a container and its anonymous volumes, even if ctx
// is already canceled. Run uses it so no error path leaves a container behind.
func (r *Runtime) discard(ctx context.Context, id string) {
	_, _ = r.cli.ContainerRemove(context.WithoutCancel(ctx), id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
}

// Inspect returns the container and whether it is running (a paused one is
// not). A missing container is (Container{}, false, nil).
func (r *Runtime) Inspect(ctx context.Context, id string) (Container, bool, error) {
	res, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return Container{}, false, nil
	}
	if err != nil {
		return Container{}, false, fmt.Errorf("inspect container: %w", err)
	}
	ci := res.Container
	c := Container{ID: ci.ID}
	if ci.NetworkSettings != nil {
		for _, bs := range ci.NetworkSettings.Ports {
			for _, b := range bs {
				if b.HostIP.String() == "127.0.0.1" && b.HostPort != "" {
					c.Addr = "127.0.0.1:" + b.HostPort
				}
			}
		}
	}
	running := ci.State != nil && ci.State.Running && !ci.State.Restarting && !ci.State.Paused
	return c, running, nil
}

// exited reports whether the container behind addr (as returned by Run) has
// died, restarted, or disappeared. Unknown addrs are never reported exited.
func (r *Runtime) exited(ctx context.Context, addr string) bool {
	r.mu.Lock()
	id, ok := r.addrs[addr]
	r.mu.Unlock()
	if !ok {
		return false
	}
	res, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return true
	}
	if err != nil {
		return false
	}
	st := res.Container.State
	return st == nil || !st.Running || st.Restarting || res.Container.RestartCount > 0
}

// Visitor is whom a health check asks as, for apps that refuse hosts they do
// not know or redirect to https. Host only goes into the request: it is never
// looked up. "" is the address asked. Proto is X-Forwarded-Proto as the proxy
// sends it, "" for none.
type Visitor struct{ Host, Proto string }

// WaitHealthy polls GET http://addr<path> as a visitor until a healthy
// response arrives: under 400, or under 500 on "/" when path is "". It fails when the timeout passes or the container has exited.
func (r *Runtime) WaitHealthy(ctx context.Context, addr, path string, as Visitor, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	limit := 400
	if path == "" {
		path, limit = "/", 500
	}
	hc := &http.Client{
		Timeout: time.Second,
		// The answer comes from user code: headers are capped, the body is
		// never read.
		Transport: &http.Transport{MaxResponseHeaderBytes: 64 << 10, DisableKeepAlives: true},
		// A redirect is already a healthy answer; never follow it off host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	// Every 25 ms at first, then ever less often, to a quarter of a second after
	// 10 s: any number of apps may be asked at once, and what is slow by then is
	// not made noticeably slower.
	start := time.Now()
	pause := func() <-chan time.Time {
		return time.After(min(max(25*time.Millisecond, time.Since(start)/40), 250*time.Millisecond))
	}
	status := 0
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, nil)
		if err != nil {
			return err
		}
		req.Host = as.Host // the connection still goes to addr
		if as.Proto != "" {
			req.Header.Set("X-Forwarded-Proto", as.Proto)
		}
		resp, err := hc.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if status = resp.StatusCode; status < limit {
				return nil
			}
		}
		if r.exited(ctx, addr) {
			return errExited
		}
		select {
		case <-ctx.Done():
			if status != 0 {
				return &UnhealthyError{Status: status, Host: as.Host}
			}
			return fmt.Errorf("not healthy after %v", time.Since(start).Round(100*time.Millisecond)) // ctx may end before timeout
		case <-pause():
		}
	}
}

// Stop sends SIGTERM, waits up to the container's StopGrace (10 s by default),
// then removes the container and its anonymous volumes. A missing container is not an error; a container without
// the label hanrel=1 is refused and left alone.
func (r *Runtime) Stop(ctx context.Context, id string) error { return r.stop(ctx, id, true) }

func (r *Runtime) stop(ctx context.Context, id string, volumes bool) error {
	var grace *int // nil is the container's own, else Docker's 10 s
	res, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("inspect container: %w", err)
	}
	if err == nil {
		// A name can be taken by a container hanrel did not create; never remove it.
		if res.Container.Config == nil || res.Container.Config.Labels["hanrel"] != "1" {
			return fmt.Errorf("refusing to stop container %s: it lacks the label hanrel=1", id)
		}
		id = res.Container.ID
		if !volumes && res.Container.Config.Labels["hanrel.role"] != "database" {
			grace = new(evictGrace) // every site waits for this at a start; an app's own can be minutes
		}
	}
	r.mu.Lock()
	for a, cid := range r.addrs {
		if cid == id || strings.HasPrefix(cid, id) {
			delete(r.addrs, a)
		}
	}
	r.mu.Unlock()
	if err != nil { // not found: nothing to stop
		return nil
	}
	_, err = r.cli.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: grace})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("stop container: %w", err)
	}
	_, err = r.cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: volumes})
	if cerrdefs.IsConflict(err) && strings.Contains(err.Error(), "already in progress") {
		err = r.removed(ctx, id, err) // by somebody else, as a deletion and a restore may at a start
	}
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove container: %w", err)
	}
	if !volumes {
		return nil
	}
	var mounts []mount.Mount
	for _, m := range res.Container.Mounts {
		mounts = append(mounts, mount.Mount{Type: m.Type, Source: m.Name})
	}
	r.dropScratch(ctx, strings.TrimPrefix(res.Container.Name, "/"), mounts)
	return nil
}

// removed waits until container id, which is being removed, is gone. It returns
// conflict if that takes too long.
func (r *Runtime) removed(ctx context.Context, id string, conflict error) error {
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); {
		if _, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{}); err != nil {
			return err // not found, as a rule
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return conflict
}

// Logs copies the container's stdout and stderr to w. With follow it blocks
// until the container stops or ctx is canceled.
func (r *Runtime) Logs(ctx context.Context, id string, follow bool, w io.Writer) error {
	rc, err := r.cli.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Follow: follow})
	if err != nil {
		return fmt.Errorf("container logs: %w", err)
	}
	defer func() { _ = rc.Close() }()
	_, err = stdcopy.StdCopy(w, w, rc)
	return err
}

// RemoveImage deletes an image reference. A missing image is not an error.
func (r *Runtime) RemoveImage(ctx context.Context, ref string) error {
	_, err := r.cli.ImageRemove(ctx, ref, client.ImageRemoveOptions{PruneChildren: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove image: %w", err)
	}
	return nil
}

// OnceSpec describes a one-shot container. Every field comes from hanrel
// code, never from a user.
type OnceSpec struct {
	Image string
	Cmd   []string
	// Binds are "hostAbs:containerAbs:ro" or ":rw". Both paths are absolute
	// and Clean, with no ',' or ':'. A missing host path is an error.
	Binds []string
	// Tmpfs maps an absolute container path to mount options, e.g.
	// "/root": "size=64m,mode=0700".
	Tmpfs map[string]string
	// Env is fixed K=V pairs from hanrel code, never user env.
	Env []string
	// Network is "" (no network) or "bridge" (the default Docker bridge,
	// for the Railpack planner, which resolves versions with mise).
	Network string
	// WritableRootfs drops ReadonlyRootfs, for the Railpack planner: railpack
	// writes lock files and mise's cache, data and state dirs into
	// /tmp/railpack/mise next to the baked, checked mise binary, so that dir
	// must be writable and keep the image's contents (a tmpfs would hide the
	// binary). The layer dies with the container.
	WritableRootfs bool
}

// RunOnce runs s to completion with no network (unless s.Network is
// "bridge"), CapDrop ALL, no-new-privileges, a read-only rootfs (unless
// s.WritableRootfs), DefaultLimits, labels hanrel=1 and hanrel.role=once. It
// copies the output to log, removes the container on every path, and returns
// the exit code. When ctx ends the container is killed and removed.
func (r *Runtime) RunOnce(ctx context.Context, s OnceSpec, log io.Writer) (exit int, err error) {
	if s.Image == "" {
		return 0, errors.New("once: no image")
	}
	netMode := "none"
	switch s.Network {
	case "":
	case "bridge":
		netMode = "bridge"
	default:
		return 0, fmt.Errorf("once: network %q is not allowed", s.Network)
	}
	mounts := make([]mount.Mount, 0, len(s.Binds))
	for _, b := range s.Binds {
		m, err := parseBind(b)
		if err != nil {
			return 0, err
		}
		mounts = append(mounts, m)
	}
	for p := range s.Tmpfs {
		if !cleanAbs(p) {
			return 0, fmt.Errorf("once: tmpfs path %q must be absolute and clean", p)
		}
	}

	lim := DefaultLimits
	pids := lim.PIDs
	hc := &container.HostConfig{
		LogConfig:      logLimit(),
		NetworkMode:    container.NetworkMode(netMode),
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges:true"}, // daemon default seccomp
		ReadonlyRootfs: !s.WritableRootfs,
		Mounts:         mounts,
		Tmpfs:          s.Tmpfs,
		Runtime:        r.OCIRuntime(),
		Resources:      container.Resources{NanoCPUs: lim.NanoCPUs, Memory: lim.MemoryBytes, MemorySwap: lim.MemoryBytes, PidsLimit: &pids},
	}
	cfg := &container.Config{Image: s.Image, Cmd: s.Cmd, Env: s.Env, Labels: map[string]string{"hanrel": "1", "hanrel.role": "once"}}
	res, err := r.create(ctx, client.ContainerCreateOptions{Config: cfg, HostConfig: hc})
	if err != nil {
		return 0, fmt.Errorf("once: create container: %w", err)
	}
	defer r.discard(ctx, res.ID) // force remove on a fresh context also kills it
	wait := r.cli.ContainerWait(ctx, res.ID, client.ContainerWaitOptions{Condition: container.WaitConditionNextExit})
	if _, err := r.cli.ContainerStart(ctx, res.ID, client.ContainerStartOptions{}); err != nil {
		return 0, fmt.Errorf("once: start container: %w", err)
	}
	// Follow ends when the container exits or ctx ends.
	if err := r.Logs(ctx, res.ID, true, log); err != nil && ctx.Err() == nil {
		return 0, fmt.Errorf("once: %w", err)
	}
	select {
	case w := <-wait.Result:
		if w.Error != nil {
			return 0, fmt.Errorf("once: wait: %s", w.Error.Message)
		}
		return int(w.StatusCode), nil
	case err := <-wait.Error:
		return 0, fmt.Errorf("once: wait: %w", err)
	}
}

// parseBind turns "hostAbs:containerAbs:ro|rw" into a bind mount.
func parseBind(b string) (mount.Mount, error) {
	parts := strings.Split(b, ":")
	if len(parts) != 3 || !cleanAbs(parts[0]) || !cleanAbs(parts[1]) || strings.Contains(b, ",") {
		return mount.Mount{}, fmt.Errorf("once: bind %q must be hostAbs:containerAbs:ro|rw with clean paths and no ','", b)
	}
	if parts[2] != "ro" && parts[2] != "rw" {
		return mount.Mount{}, fmt.Errorf("once: bind %q mode must be ro or rw", b)
	}
	// Mounts, not Binds: a missing source is an error instead of a root owned
	// directory the daemon creates.
	return mount.Mount{Type: mount.TypeBind, Source: parts[0], Target: parts[1], ReadOnly: parts[2] == "ro"}, nil
}

func cleanAbs(p string) bool { return filepath.IsAbs(p) && filepath.Clean(p) == p }

// imageIDRe is an image ID as the daemon reports it.
var imageIDRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ImageID returns the ID of the image ref names now.
func (r *Runtime) ImageID(ctx context.Context, ref string) (string, error) {
	res, err := r.cli.ImageInspect(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("inspect image: %w", err)
	}
	if !imageIDRe.MatchString(res.ID) {
		return "", fmt.Errorf("inspect image %s: unexpected ID %q", ref, res.ID)
	}
	return res.ID, nil
}

// ContainerSizes returns how much each of hanrel's containers has written to its
// own file system, by ID. Volumes do not count.
func (r *Runtime) ContainerSizes(ctx context.Context) (map[string]int64, error) {
	res, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Size: true, Filters: client.Filters{}.Add("label", "hanrel=1")})
	if err != nil {
		return nil, fmt.Errorf("size of containers: %w", err)
	}
	out := make(map[string]int64, len(res.Items))
	for _, c := range res.Items {
		out[c.ID] = c.SizeRw
	}
	return out, nil
}

// ImageExists reports whether the image ref is on this server.
func (r *Runtime) ImageExists(ctx context.Context, ref string) (bool, error) {
	_, err := r.cli.ImageInspect(ctx, ref)
	if cerrdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect image: %w", err)
	}
	return true, nil
}

// ImageLabel returns a label of the image ref names now, "" if the image or
// the label is missing. A repo's own Dockerfile can set any label, so the
// value is untrusted.
func (r *Runtime) ImageLabel(ctx context.Context, ref, key string) (string, error) {
	res, err := r.cli.ImageInspect(ctx, ref)
	if cerrdefs.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect image: %w", err)
	}
	if res.Config == nil {
		return "", nil
	}
	return res.Config.Labels[key], nil
}
