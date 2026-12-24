// Package deploytest has in-memory fakes of the deploy Builder and Runner for
// tests that must not need Docker. Fake containers are real loopback HTTP
// servers that answer every request with their container name, so a
// proxy.Router pointed at one can be checked end to end.
package deploytest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/runtime"
)

// Commit is the commit a fake build reports when the request names none
// (WantCommit ""); otherwise it reports WantCommit, like a real fetch.
const Commit = "0123456789abcdef0123456789abcdef01234567"

// Builder records build requests. Output is written to the request's Log;
// a non nil Err fails the build after that. A non nil Block makes Build wait,
// after writing Output, until Block is closed or ctx ends (then it returns
// ctx.Err(), like a killed build). With Uncancellable it waits for Block
// alone and then succeeds, like a build that finishes as it is cancelled.
type Builder struct {
	mu            sync.Mutex
	requests      []build.Request
	Output        string
	Err           error
	Block         chan struct{}
	Uncancellable bool
	files         map[string]string
	readErr       error
}

func (b *Builder) Build(ctx context.Context, r build.Request) (build.Result, error) {
	b.mu.Lock()
	b.requests = append(b.requests, r)
	out, err, block, done := b.Output, b.Err, b.Block, ctx.Done()
	if b.Uncancellable {
		done = nil
	}
	b.mu.Unlock()
	if out == "" {
		out = "building " + r.ImageTag + "\n"
	}
	if r.Log != nil {
		_, _ = io.WriteString(r.Log, out)
	}
	if block != nil {
		select {
		case <-block:
		case <-done:
			return build.Result{}, ctx.Err()
		}
	}
	if err != nil {
		return build.Result{}, err
	}
	if r.WantCommit != "" {
		return build.Result{Image: r.ImageTag, Commit: r.WantCommit}, nil
	}
	return build.Result{Image: r.ImageTag, Commit: Commit}, nil
}

// SetFile makes ReadFile return data for commit ("" is every commit); an
// empty data means the commit has no such file.
func (b *Builder) SetFile(commit, data string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.files == nil {
		b.files = map[string]string{}
	}
	b.files[commit] = data
}

// SetReadErr makes ReadFile fail with err (nil restores it).
func (b *Builder) SetReadErr(err error) {
	b.mu.Lock()
	b.readErr = err
	b.mu.Unlock()
}

func (b *Builder) ReadFile(_ context.Context, r build.Request, _ string, _ int64) ([]byte, string, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.readErr != nil {
		return nil, "", false, b.readErr
	}
	commit := r.WantCommit
	if commit == "" {
		commit = Commit
	}
	data, ok := b.files[commit]
	if !ok {
		data = b.files[""]
	}
	return []byte(data), commit, data != "", nil
}

// Requests returns a copy of every request seen so far.
func (b *Builder) Requests() []build.Request {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]build.Request(nil), b.requests...)
}

// SetErr changes the error later builds return.
func (b *Builder) SetErr(err error) {
	b.mu.Lock()
	b.Err = err
	b.mu.Unlock()
}

type container struct {
	spec    runtime.RunSpec
	srv     *httptest.Server
	running bool
	paused  atomic.Bool
}

// Runner fakes runtime.Runtime. Call Close (or register it with t.Cleanup)
// to shut down the servers of containers still running.
type Runner struct {
	// JobExit and JobBlock drive RunJob; set them before it is called.
	JobExit  int
	JobBlock chan struct{}
	// OnDown, set before use, is called right before a running container is
	// stopped, halted or removed, with its address.
	OnDown func(name, addr string)

	labels      map[string]string // by image
	output      string
	postmortem  runtime.Postmortem
	outputErr   error
	jobs        []runtime.RunSpec
	mu          sync.Mutex
	n           int
	containers  map[string]*container
	specs       []runtime.RunSpec
	networks    []string
	removed     []string
	lost        map[string]bool
	sizes       map[string]int64
	volumeSizes map[string]int64
	healthErr   error
	health      func(ctx context.Context, name string) error
	runErr      error
	volumes     map[string]bool
	stopErr     error
	stopSkip    int // with stopOnce: stops that still work before the failing one
	stopOnce    bool
	calls       []string // Pause, Unpause, Halt, Start and Run, with the container name
	startErr    error
	halt        func(name string, grace time.Duration) error
	pausedHits  atomic.Int32
	shared      bool // two running containers had the same volume

	asked                 []string // who each health check asked as
	exit                  func(runtime.Exits)
	inspectErr            error
	listDelay             time.Duration
	healthDelay           time.Duration
	inHealth, maxInHealth int
}

func (r *Runner) EnsureNetwork(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.networks = append(r.networks, name)
	return nil
}

func (r *Runner) RemoveNetwork(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.containers {
		if c.running && c.spec.Network == name {
			return nil
		}
	}
	r.networks = slices.DeleteFunc(r.networks, func(n string) bool { return n == name })
	return nil
}

// Run starts a loopback server that answers with s.Name. Like Docker, a name
// already in use (running or stopped) or an image passed to RemoveImage is
// an error.
func (r *Runner) Run(_ context.Context, s runtime.RunSpec) (runtime.Container, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.specs = append(r.specs, s)
	if r.runErr != nil {
		return runtime.Container{}, r.runErr
	}
	if slices.Contains(r.removed, s.Image) {
		return runtime.Container{}, fmt.Errorf("no such image: %s", s.Image)
	}
	for _, c := range r.containers {
		if c.spec.Name == s.Name {
			return runtime.Container{}, fmt.Errorf("container name %s already in use", s.Name)
		}
	}
	if r.containers == nil {
		r.containers = map[string]*container{}
	}
	if r.volumes == nil {
		r.volumes = map[string]bool{}
	}
	if s.CacheVolume != "" { // as if every image were a Next.js one
		r.volumes[s.CacheVolume] = true
	}
	if s.Volume != nil {
		r.volumes[s.Volume.Name] = true
		for _, c := range r.containers {
			r.shared = r.shared || (c.running && c.spec.Volume != nil && c.spec.Volume.Name == s.Volume.Name)
		}
	}
	r.n++
	id := fmt.Sprintf("c%d", r.n)
	c := &container{spec: s}
	r.containers[id] = c
	r.serve(c)
	r.calls = append(r.calls, "run "+s.Name)
	return runtime.Container{ID: id, Addr: r.containers[id].addr()}, nil
}

// serve starts c's server on a new port.
func (r *Runner) serve(c *container) {
	name := c.spec.Name
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if c.paused.Load() {
			r.pausedHits.Add(1)
		}
		_, _ = io.WriteString(w, name)
	}))
	c.running = true
}

// byName returns the ID of the container called id, or id itself.
func (r *Runner) byName(id string) string {
	for cid, c := range r.containers {
		if c.spec.Name == id {
			return cid
		}
	}
	return id
}

// Pause freezes a running container.
func (r *Runner) Pause(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.containers[r.byName(id)]; ok && c.running {
		c.paused.Store(true)
		r.calls = append(r.calls, "pause "+c.spec.Name)
	}
	return nil
}

// Unpause resumes a paused container.
func (r *Runner) Unpause(_ context.Context, id string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.containers[r.byName(id)]
	if !ok || !c.running || !c.paused.Load() {
		return false, nil
	}
	c.paused.Store(false)
	r.calls = append(r.calls, "unpause "+c.spec.Name)
	return true, nil
}

// Halt stops a container and keeps it for Start.
func (r *Runner) Halt(_ context.Context, id string, grace time.Duration) error {
	r.goesDown(id)
	r.mu.Lock()
	if c, ok := r.containers[r.byName(id)]; ok {
		if r.halt != nil {
			if err := r.halt(c.spec.Name, grace); err != nil {
				r.mu.Unlock()
				return err
			}
		}
	}
	c, ok := r.containers[r.byName(id)]
	was := ok && c.running
	if was {
		c.running = false
		c.paused.Store(false)
		r.calls = append(r.calls, "halt "+c.spec.Name)
	}
	r.mu.Unlock()
	if was {
		c.srv.Close()
	}
	return nil
}

// Start starts a halted or killed container, on a new address.
func (r *Runner) Start(_ context.Context, id string) (runtime.Container, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.containers[id]
	if !ok {
		return runtime.Container{}, errors.New("no such container")
	}
	if r.startErr != nil {
		return runtime.Container{}, r.startErr
	}
	if !c.running {
		for _, x := range r.containers {
			r.shared = r.shared || (x.running && x.spec.Volume != nil && c.spec.Volume != nil && x.spec.Volume.Name == c.spec.Volume.Name)
		}
		r.serve(c)
		r.calls = append(r.calls, "start "+c.spec.Name)
	}
	return runtime.Container{ID: id, Addr: c.addr()}, nil
}

// SetHalt makes every Halt ask f first, which must not call the Runner; an
// error leaves the container running.
func (r *Runner) SetHalt(f func(name string, grace time.Duration) error) {
	r.mu.Lock()
	r.halt = f
	r.mu.Unlock()
}

// SetStartErr makes Start fail with err (nil restores it).
func (r *Runner) SetStartErr(err error) {
	r.mu.Lock()
	r.startErr = err
	r.mu.Unlock()
}

// Calls returns the pause, unpause, halt, start and run calls that did
// something, in order, and forgets them.
func (r *Runner) Calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.calls
	r.calls = nil
	return out
}

// PausedHits is how many requests reached a paused container.
func (r *Runner) PausedHits() int { return int(r.pausedHits.Load()) }

// addr is the published address, "" without a published port.
func (c *container) addr() string {
	if c.spec.Port == 0 {
		return ""
	}
	return c.srv.Listener.Addr().String()
}

// SetListDelay makes every Containers call take d.
func (r *Runner) SetListDelay(d time.Duration) {
	r.mu.Lock()
	r.listDelay = d
	r.mu.Unlock()
}

// SetInspectErr makes Inspect fail with err (nil restores it).
func (r *Runner) SetInspectErr(err error) {
	r.mu.Lock()
	r.inspectErr = err
	r.mu.Unlock()
}

func (r *Runner) Inspect(_ context.Context, id string) (runtime.Container, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inspectErr != nil {
		return runtime.Container{}, false, r.inspectErr
	}
	c, ok := r.containers[id]
	if !ok {
		return runtime.Container{}, false, nil
	}
	return runtime.Container{ID: id, Addr: c.addr()}, c.running && !c.paused.Load(), nil
}

// WaitHealthy returns the error set by SetHealthErr, else nil if a running
// container serves addr.
func (r *Runner) WaitHealthy(ctx context.Context, addr, _ string, as runtime.Visitor, _ time.Duration) error {
	r.mu.Lock()
	r.inHealth++
	r.asked = append(r.asked, strings.TrimPrefix(as.Proto+"://"+as.Host, "://"))
	r.maxInHealth = max(r.maxInHealth, r.inHealth)
	delay := r.healthDelay
	r.mu.Unlock()
	time.Sleep(delay)
	name, hook := "", r.hook()
	r.mu.Lock()
	for _, c := range r.containers {
		if c.running && c.srv.Listener.Addr().String() == addr {
			name = c.spec.Name
		}
	}
	r.mu.Unlock()
	var err error
	if hook != nil {
		err = hook(ctx, name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inHealth--
	if err != nil {
		return err
	}
	if r.healthErr != nil {
		return r.healthErr
	}
	for _, c := range r.containers {
		if c.running && c.srv.Listener.Addr().String() == addr {
			return nil
		}
	}
	return errors.New("no running container at " + addr)
}

// RunJob records s, writes "job <name>" and every env value to log, and
// returns JobExit. With a non nil JobBlock it first waits for that or ctx.
func (r *Runner) RunJob(ctx context.Context, s runtime.RunSpec, log io.Writer) (int, error) {
	r.mu.Lock()
	r.jobs = append(r.jobs, s)
	block, exit := r.JobBlock, r.JobExit
	r.mu.Unlock()
	_, _ = fmt.Fprintf(log, "job %s env %v\n", s.Name, s.Env)
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return exit, nil
}

// Jobs returns a copy of every RunSpec passed to RunJob.
func (r *Runner) Jobs() []runtime.RunSpec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]runtime.RunSpec(nil), r.jobs...)
}

// WaitPort is healthy like WaitHealthy, for a container that publishes no port.
func (r *Runner) WaitPort(ctx context.Context, id, _ string, _ int, _, host string, _ time.Duration) error {
	if hook := r.hook(); hook != nil {
		r.mu.Lock()
		name := ""
		if c := r.containers[id]; c != nil {
			name = c.spec.Name
		}
		r.mu.Unlock()
		if err := hook(ctx, name); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, host)
	return r.up(id)
}

// SetOutput sets what a container that fails has printed, and how it ended.
func (r *Runner) SetOutput(text string, p runtime.Postmortem) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.output, r.postmortem = text, p
}

// SetOutputErr makes reading that output fail, after what SetOutput set.
func (r *Runner) SetOutputErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.outputErr = err
}

// Postmortem answers what SetOutput set. The container must still be there.
func (r *Runner) Postmortem(_ context.Context, id string, _ int, log io.Writer) (runtime.Postmortem, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.containers[id]; !ok {
		return runtime.Postmortem{}, errors.New("no such container")
	}
	_, err := io.WriteString(log, r.output)
	return r.postmortem, errors.Join(err, r.outputErr)
}

// WaitUp is healthy at once if the container runs and no health error is set.
func (r *Runner) WaitUp(_ context.Context, id string, _ time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.up(id)
}

func (r *Runner) up(id string) error {
	if r.healthErr != nil {
		return r.healthErr
	}
	if c, ok := r.containers[id]; !ok || !c.running {
		return errors.New("container is not running")
	}
	return nil
}

// Capacity is the reference box: 8 CPUs and 32 GB.
func (r *Runner) Capacity() (cpuMillis, memoryMB int64) { return 8000, 32 << 10 }

func (r *Runner) VolumeExists(_ context.Context, name string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.volumes[name], nil
}

func (r *Runner) Volumes(context.Context) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.volumes)), nil
}

func (r *Runner) RemoveVolume(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.volumes, name)
	return nil
}

// SharedDisk reports whether two running containers ever mounted one volume.
func (r *Runner) SharedDisk() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.shared
}

// SetStopErr makes every Stop fail with err (nil restores it).
func (r *Runner) SetStopErr(err error) {
	r.mu.Lock()
	r.stopErr, r.stopOnce, r.stopSkip = err, false, 0
	r.mu.Unlock()
}

// SetStopErrOnce makes one Stop of a running container fail with err, after
// skip that work.
func (r *Runner) SetStopErrOnce(err error, skip int) {
	r.mu.Lock()
	r.stopErr, r.stopOnce, r.stopSkip = err, true, skip
	r.mu.Unlock()
}

// Stop removes the container, found by ID or, like Docker, by name. A
// missing container is not an error.
func (r *Runner) Stop(_ context.Context, id string) error {
	r.goesDown(id)
	r.mu.Lock()
	for cid, c := range r.containers {
		if c.spec.Name == id {
			id = cid
		}
	}
	c, ok := r.containers[id]
	if err := r.stopErr; ok && err != nil {
		if r.stopOnce && r.stopSkip > 0 {
			r.stopSkip--
		} else {
			if r.stopOnce {
				r.stopErr = nil
			}
			r.mu.Unlock()
			return err
		}
	}
	delete(r.containers, id)
	r.mu.Unlock()
	if ok && c.running {
		c.srv.Close()
	}
	return nil
}

// ImageLabel returns what SetImageLabel set, whatever the key.
func (r *Runner) ImageLabel(_ context.Context, ref, _ string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.labels[ref], nil
}

func (r *Runner) SetImageLabel(ref, value string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.labels == nil {
		r.labels = map[string]string{}
	}
	r.labels[ref] = value
}

// Exits passes on what Exit is called with.
func (r *Runner) Exits(ctx context.Context, since time.Time, each func(runtime.Exits)) (time.Time, error) {
	r.mu.Lock()
	r.exit = each
	r.mu.Unlock()
	<-ctx.Done()
	return since, ctx.Err()
}

// Exit tells the caller of Exits, if there is one yet, of x.
func (r *Runner) Exit(x runtime.Exits) bool {
	r.mu.Lock()
	each := r.exit
	r.mu.Unlock()
	if each == nil {
		return false
	}
	each(x)
	return true
}

// Containers returns every container, killed and halted ones as exited.
func (r *Runner) Containers(context.Context) ([]runtime.Found, error) {
	r.mu.Lock()
	delay := r.listDelay
	r.mu.Unlock()
	time.Sleep(delay)
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []runtime.Found
	for id, c := range r.containers {
		f := runtime.Found{ID: id, Name: c.spec.Name, Labels: c.spec.Labels, State: "exited"}
		if c.paused.Load() {
			f.State = "paused"
		} else if c.running {
			f.State = "running"
		}
		out = append(out, f)
	}
	return out, nil
}

// VolumeInfos returns what SetVolumeSizes set, 0 for other volumes.
func (r *Runner) VolumeInfos(context.Context) (map[string]runtime.VolumeInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]runtime.VolumeInfo{}
	for name := range r.volumes {
		out[name] = runtime.VolumeInfo{Size: r.volumeSizes[name]}
	}
	return out, nil
}

func (r *Runner) SetVolumeSizes(byName map[string]int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.volumeSizes = byName
}

// ContainerSizes returns what SetSizes set, by container name, 0 for others.
func (r *Runner) ContainerSizes(context.Context) (map[string]int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]int64{}
	for id, c := range r.containers {
		out[id] = r.sizes[c.spec.Name]
	}
	return out, nil
}

func (r *Runner) SetSizes(byName map[string]int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sizes = byName
}

// ImageExists is true for every image that was not removed (RemoveImage, LoseImage).
func (r *Runner) ImageExists(_ context.Context, ref string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.lost[ref] && !slices.Contains(r.removed, ref), nil
}

// LoseImage makes an image missing without a RemoveImage, as on another box.
func (r *Runner) LoseImage(ref string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lost == nil {
		r.lost = map[string]bool{}
	}
	r.lost[ref] = true
}

func (r *Runner) RemoveImage(_ context.Context, ref string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removed = append(r.removed, ref)
	return nil
}

func (r *Runner) goesDown(id string) {
	r.mu.Lock()
	c, ok := r.containers[r.byName(id)]
	ok = ok && c.running
	r.mu.Unlock()
	if ok && r.OnDown != nil {
		r.OnDown(c.spec.Name, c.addr())
	}
}

// Kill stops a container but keeps it, like a crash or a daemon restart.
func (r *Runner) Kill(id string) {
	r.mu.Lock()
	c, ok := r.containers[id]
	wasRunning := ok && c.running
	if ok {
		c.running = false
	}
	r.mu.Unlock()
	if wasRunning {
		c.srv.Close()
	}
}

// SetHealthErr makes WaitHealthy fail with err (nil restores health checks).
func (r *Runner) SetHealthErr(err error) {
	r.mu.Lock()
	r.healthErr = err
	r.mu.Unlock()
}

// SetHealth makes every WaitHealthy also ask f, with the container's name.
func (r *Runner) SetHealth(f func(ctx context.Context, name string) error) {
	r.mu.Lock()
	r.health = f
	r.mu.Unlock()
}

func (r *Runner) hook() func(context.Context, string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.health
}

// Asked returns what each health check asked for, in order, and forgets it:
// "https://host" for a published container, "name:port" for another.
func (r *Runner) Asked() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.asked
	r.asked = nil
	return out
}

// SetHealthDelay makes every WaitHealthy call take d.
func (r *Runner) SetHealthDelay(d time.Duration) {
	r.mu.Lock()
	r.healthDelay = d
	r.mu.Unlock()
}

// MaxConcurrentHealth returns the most WaitHealthy calls seen in flight at once.
func (r *Runner) MaxConcurrentHealth() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.maxInHealth
}

// SetRunErr makes Run fail with err (nil restores it).
func (r *Runner) SetRunErr(err error) {
	r.mu.Lock()
	r.runErr = err
	r.mu.Unlock()
}

// ContainerNames returns the name of every container, running or not.
func (r *Runner) ContainerNames() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var names []string
	for _, c := range r.containers {
		names = append(names, c.spec.Name)
	}
	return names
}

// Running returns the IDs of running containers.
func (r *Runner) Running() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var ids []string
	for id, c := range r.containers {
		if c.running {
			ids = append(ids, id)
		}
	}
	return ids
}

// Specs returns a copy of every RunSpec passed to Run.
func (r *Runner) Specs() []runtime.RunSpec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]runtime.RunSpec(nil), r.specs...)
}

// Networks returns every name passed to EnsureNetwork.
func (r *Runner) Networks() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.networks...)
}

// RemovedImages returns every ref passed to RemoveImage.
func (r *Runner) RemovedImages() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.removed...)
}

// Close shuts down the servers of running containers.
func (r *Runner) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.containers {
		if c.running {
			c.srv.Close()
			c.running = false
		}
	}
}
