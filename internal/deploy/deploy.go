// Package deploy orchestrates builds, zero downtime container swaps,
// rollbacks, and restoring routes after a restart.
package deploy

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

// ErrPaused is all a team sees of an egress policy that is not in place: a
// whole sentence, shown as it is.
var ErrPaused = errors.New("Deploys are paused because this server failed a firewall check. Ask the server owner to repair it.") //nolint:staticcheck // ST1005: not wrapped, shown to users

// ErrImagePruned means a rollback target's image was removed to keep only
// the newest images.
var ErrImagePruned = errors.New("image pruned")

// ErrHostsUnread means a restore could not read from the database what is live:
// nothing at all is served then. The error of an app that did not come back is
// never this one.
var ErrHostsUnread = errors.New("cannot read from the database which apps are live, so none can be served")

// ErrServiceDeleted means a deploy's service no longer exists.
var ErrServiceDeleted = errors.New("the service was deleted")

const (
	keepImages          = 10
	keepPreviewImages   = 3
	healthTimeout       = 60 * time.Second
	defaultBuildTimeout = 30 * time.Minute
	restoreParallel     = 8
	defaultDrain        = 30 * time.Second // open requests of a replaced container
	workerUp            = 5 * time.Second  // a worker is healthy after running this long
	shutdownDrain       = 15 * time.Second // each old container, once hanrel shuts down
)

// Builder is satisfied by *build.Builder.
type Builder interface {
	Build(ctx context.Context, r build.Request) (build.Result, error)
	ReadFile(ctx context.Context, r build.Request, name string, limit int64) (data []byte, commit string, ok bool, err error)
}

// Runner is satisfied by *runtime.Runtime.
type Runner interface {
	EnsureNetwork(ctx context.Context, name string) error
	RemoveNetwork(ctx context.Context, name string) error
	Run(ctx context.Context, s runtime.RunSpec) (runtime.Container, error)
	RunJob(ctx context.Context, s runtime.RunSpec, log io.Writer) (exit int, err error)
	Inspect(ctx context.Context, id string) (runtime.Container, bool, error)
	WaitHealthy(ctx context.Context, addr, path string, as runtime.Visitor, timeout time.Duration) error
	WaitPort(ctx context.Context, id, network string, port int, path, host string, timeout time.Duration) error
	WaitUp(ctx context.Context, id string, d time.Duration) error
	Postmortem(ctx context.Context, id string, lines int, log io.Writer) (runtime.Postmortem, error)
	Capacity() (cpuMillis, memoryMB int64)
	VolumeExists(ctx context.Context, name string) (bool, error)
	Volumes(ctx context.Context) ([]string, error)
	RemoveVolume(ctx context.Context, name string) error
	Stop(ctx context.Context, id string) error
	Pause(ctx context.Context, id string) error
	Unpause(ctx context.Context, id string) (bool, error)
	Halt(ctx context.Context, id string, grace time.Duration) error
	Start(ctx context.Context, id string) (runtime.Container, error)
	RemoveImage(ctx context.Context, ref string) error
	ImageExists(ctx context.Context, ref string) (bool, error)
	ImageLabel(ctx context.Context, ref, key string) (string, error)
	ContainerSizes(ctx context.Context) (map[string]int64, error)
	Containers(ctx context.Context) ([]runtime.Found, error)
	Exits(ctx context.Context, since time.Time, each func(runtime.Exits)) (time.Time, error)
	VolumeInfos(ctx context.Context) (map[string]runtime.VolumeInfo, error)
}

// Deployer runs deploys. Deploys of one service in production, or in one
// preview, are serialized; everything else deploys in parallel. A Deployer must not be copied after first use.
type Deployer struct {
	Store               *store.Store
	Builder             Builder
	Runner              Runner
	Router              *proxy.Router
	Key                 []byte
	BaseDomain, DataDir string
	TLS                 bool   // visitors come over https
	PreviewDomain       string // preview hosts live under it; "" means BaseDomain
	// AppURL is where a public host is reached, with the port if it is not the
	// scheme's own; nil means https://host.
	AppURL func(host string) string
	// PointHere asks DNS which of a project's custom domains point at this box;
	// one without a definite answer is left out. nil: nothing is asked. See
	// domains.Manager and CheckDomains.
	PointHere func(ctx context.Context, p store.Project) (map[string]bool, error)
	// DrainDelay is how long a replaced container always keeps running before
	// hanrel waits for its open requests: 2 s in serve. 0 (unit tests) stops
	// it synchronously without waiting.
	DrainDelay   time.Duration
	BuildTimeout time.Duration // 0 means 30 minutes
	// ReclaimWait is how long production, making room, waits in all for
	// previews that are busy changing before it goes on without them. 0 means
	// 3 seconds.
	ReclaimWait time.Duration
	// Egress checks the egress policy before every build and every
	// container start (deploys, rollbacks, Restore); an error refuses them.
	// nil skips it: dev Macs and --allow-rootful CI.
	Egress func(ctx context.Context) error
	// Tokens returns a read token for a project linked to a GitHub repo
	// (GitHubRepoID != 0). nil: builds fetch without one.
	Tokens func(ctx context.Context, p store.Project) (string, error)
	// Data runs the managed databases; nil is none, for previews too.
	Data Data
	// Memory returns the box's available and total memory in bytes; a wake
	// starts nothing while under a tenth is free (memory.go). nil skips the check.
	Memory func() (avail, total uint64)
	// DiskFree returns what is free where Docker and hanrel keep their data;
	// see disk.go. nil skips every check of it. DiskFloor is what is kept free
	// for production; 0 is the constant DiskFloor.
	DiskFree  func() (DiskSpace, error)
	DiskFloor uint64
	// Companions returns the containers of a preview that are not services of
	// its project, such as its own Redis. They sleep and wake with it (see
	// Companion). It is never called for production, whose databases never
	// sleep. nil: there are none.
	Companions func(ctx context.Context, projectID, previewID string) ([]Companion, error)
	// StopIdle stops what previews share and none that is awake uses, when
	// memory is short, and reports whether it stopped any. It never waits. nil:
	// there is nothing.
	StopIdle func(ctx context.Context) bool

	disk      diskState
	repairs   Repairs         // of live deploys, see reconcile.go
	repairing map[string]bool // projects a service is being started again in
	mu        sync.Mutex
	locks     map[string]*sync.Mutex
	builds    map[string]map[*context.CancelFunc]bool // running deploys by service ID and by preview ID
	drains    sync.WaitGroup
	jobs      map[string]*job                 // running cron runs by slot.lockKey
	jobSlots  map[bool]chan struct{}          // places for cron runs, previews' under true; made on first use
	cronRuns  sync.WaitGroup                  // runs RunCron started
	uploads   map[string]string               // uploaded directory by the ID of a deploy that builds it
	closing   chan struct{}                   // closed by WaitDrains; see closingLocked
	groups    map[groupKey]*group             // see sleep.go
	turns     map[string]chan struct{}        // places to start a waking container; see memory.go
	wakes     map[groupKey]context.CancelFunc // running wakes of previews
	replacing sync.Mutex                      // one replaced deploy makes way at a time
	closed    bool                            // set by WaitDrains; later releases stop old containers at once
}

// closingLocked returns the channel WaitDrains closes. d.mu must be held.
func (d *Deployer) closingLocked() chan struct{} {
	if d.closing == nil {
		d.closing = make(chan struct{})
	}
	return d.closing
}

// WaitDrains ends the waits of delayed stops of superseded containers and
// waits for the stops (at most shutdownDrain; Restore stops what is left).
// Call it after
// every deploy has finished, before the process (or an in process test) moves
// on. A deploy that still finishes later (a shutdown that timed out) stops its
// superseded container synchronously instead of scheduling a drain.
func (d *Deployer) WaitDrains() {
	d.mu.Lock()
	if !d.closed {
		close(d.closingLocked())
	}
	d.closed = true
	d.mu.Unlock()
	d.drains.Wait()
}

// Host is the hostname a project's primary service is served on.
func Host(p store.Project, baseDomain string) string { return p.Name + "." + baseDomain }

// BuildLogPath is <dataDir>/logs/<deployID>.build.log.
func BuildLogPath(dataDir, deployID string) string {
	return filepath.Join(dataDir, "logs", deployID+".build.log")
}

// Network is the bridge network a project's containers run on.
func Network(p store.Project) string { return "hanrel-" + p.Name }

func containerFor(p store.Project, dep store.Deploy) string { return "hanrel-" + p.Name + "-" + dep.ID }

// lock takes the mutex of key (a slot's lockKey) and returns its unlock.
// ponytail: one mutex per slot ever deployed, never freed; a few bytes per
// preview.
func (d *Deployer) lock(key string) func() {
	d.mu.Lock()
	if d.locks == nil {
		d.locks = map[string]*sync.Mutex{}
	}
	l, ok := d.locks[key]
	if !ok {
		l = &sync.Mutex{}
		d.locks[key] = l
	}
	d.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// tryLock is lock, unless somebody holds it.
func (d *Deployer) tryLock(key string) (unlock func(), ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.locks == nil {
		d.locks = map[string]*sync.Mutex{}
	}
	l := d.locks[key]
	if l == nil {
		l = &sync.Mutex{}
		d.locks[key] = l
	}
	return l.Unlock, l.TryLock()
}

// open decrypts a sealed env. Errors never include values.
func (d *Deployer) open(sealed map[string][]byte) (map[string]string, error) {
	out := make(map[string]string, len(sealed))
	for k, v := range sealed {
		plain, err := secrets.Open(d.Key, v)
		if err != nil {
			return nil, fmt.Errorf("decrypt env %s: %w", k, err)
		}
		out[k] = string(plain)
	}
	return out, nil
}

// SecretValues returns the decrypted values to redact from dep's logs and
// errors. Production: the service's current env (both environments) plus
// dep's snapshot. Preview: dep's snapshot only, never production values:
// preview code that prints a guessed production secret must not learn from
// a "[redacted]" in its check run that the guess was right.
func (d *Deployer) SecretValues(dep store.Deploy) ([][]byte, error) {
	// Values hanrel.yaml sets are in the repo. Redacting them would only blank
	// every "info" in the log of a service with LOG_LEVEL: info.
	snap := maps.Clone(dep.Env)
	for _, k := range dep.PlainEnv {
		delete(snap, k)
	}
	envs := []map[string][]byte{snap}
	if dep.PreviewID == "" {
		for _, environment := range []string{store.EnvProduction, store.EnvPreview} {
			own, err := d.Store.OwnEnv(dep.ServiceID, environment)
			if err != nil {
				return nil, fmt.Errorf("read env: %w", err)
			}
			envs = append(envs, own)
		}
	}
	vals := [][]byte{[]byte(actionKey(d.Key, dep.ServiceID, dep.PreviewID))}
	seen := map[string]bool{}
	for _, sealed := range envs {
		env, err := d.open(sealed)
		if err != nil {
			return nil, err
		}
		for _, v := range env {
			if !seen[v] {
				seen[v] = true
				vals = append(vals, []byte(v))
				if pw := urlPassword(v); pw != "" {
					vals = append(vals, []byte(pw))
				}
			}
		}
	}
	return vals, nil
}

// HasSecrets reports whether dep ran with a value that is not public: more than
// its own addresses and what its repo says.
func HasSecrets(dep store.Deploy) bool {
	for k := range dep.Env {
		if !slices.Contains(dep.PlainEnv, k) {
			return true
		}
	}
	return false
}

func redact(s string, vals [][]byte) string {
	var b strings.Builder
	w := secrets.Redactor(&b, vals)
	_, _ = io.WriteString(w, s) // writes to a strings.Builder never fail
	_ = w.Close()
	return b.String()
}

// Deploy builds ref for the primary service and swaps it in. On failure the deploy is marked failed,
// its container is stopped, and the route and live deploy are untouched.
func (d *Deployer) Deploy(ctx context.Context, projectID, ref string) (store.Deploy, error) {
	p, err := d.Store.ProjectByID(projectID)
	if err != nil {
		return store.Deploy{}, err
	}
	if err := d.CheckDomains(ctx, p); err != nil {
		return store.Deploy{}, err
	}
	dep, err := d.Prepare(projectID, ref)
	if err != nil {
		return store.Deploy{}, err
	}
	return d.Execute(ctx, dep)
}

// Prepare records a building deploy of ref for projectID's primary service.
func (d *Deployer) Prepare(projectID, ref string) (store.Deploy, error) {
	svc, err := d.Store.PrimaryService(projectID)
	if err != nil {
		return store.Deploy{}, err
	}
	return d.PrepareService(svc, ref)
}

// PrepareService records a building deploy of ref for svc without building
// it, so a caller can return its ID at once and pass it to Execute in the
// background.
func (d *Deployer) PrepareService(svc store.Service, ref string) (store.Deploy, error) {
	return d.prepare(svc, ref, "")
}

// prepare is PrepareService of exactly commit, unless that is "". If a
// hanrel.yaml changes svc at the same moment, the deploy is of what svc is
// after it.
func (d *Deployer) prepare(svc store.Service, ref, commit string) (store.Deploy, error) {
	for {
		dep, err := d.prepareAs(svc, ref, commit)
		if !errors.Is(err, store.ErrServiceChanged) {
			return dep, err
		}
		if svc, err = d.Store.GetService(svc.ProjectID, svc.ID); err != nil {
			return store.Deploy{}, err
		}
	}
}

func (d *Deployer) prepareAs(svc store.Service, ref, commit string) (store.Deploy, error) {
	// The sealed env is snapshotted (ciphertext only): a deploy is immutable,
	// so later env and config changes only affect later deploys.
	snap, err := d.Store.Env(svc.ID, store.EnvProduction)
	if err != nil {
		return store.Deploy{}, fmt.Errorf("read env: %w", err)
	}
	p, err := d.Store.ProjectByID(svc.ProjectID)
	if err != nil {
		return store.Deploy{}, err
	}
	addresses, err := d.addressLinks(svc.ID)
	if err != nil {
		return store.Deploy{}, err
	}
	known, err := d.addAddresses(slot{p: p, svc: svc}, addresses, snap)
	if err != nil {
		return store.Deploy{}, err
	}
	public, err := d.addLinks(svc, snap)
	if err != nil {
		return store.Deploy{}, err
	}
	file, err := d.Store.BlueprintEnv(svc.ID, store.EnvProduction)
	if err != nil {
		return store.Deploy{}, fmt.Errorf("read env: %w", err)
	}
	if _, err := d.open(snap); err != nil { // fail before recording if the env cannot be decrypted
		return store.Deploy{}, err
	}
	dep, err := d.Store.CreateServiceDeploy(svc, store.Deploy{Ref: ref, Commit: commit, Status: "building", Env: snap, PlainEnv: slices.Concat(slices.Sorted(maps.Keys(file)), known, public)})
	if err != nil {
		return store.Deploy{}, err
	}
	// The (empty) log exists before the caller returns the ID, so following
	// it right away never finds it missing.
	if err := createBuildLog(d.DataDir, dep.ID); err != nil {
		return d.fail(dep, "build log", err, nil)
	}
	return dep, nil
}

// createBuildLog creates the empty build log of deployID.
func createBuildLog(dataDir, deployID string) error {
	return createLog(BuildLogPath(dataDir, deployID))
}

// createLog creates an empty 0600 log file in a 0700 dir.
func createLog(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a directory needs the x bit; 0700 is owner only. Tightens a dir that already existed.
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // path is DataDir plus a store generated ID
	if err != nil {
		return err
	}
	return f.Close()
}

// appendLog adds text to a log createLog made.
func appendLog(path, text string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // path is DataDir plus a store generated ID
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, text)
	return errors.Join(err, f.Close())
}

// PrepareRollback records a starting deploy that reuses the image of deployID.
func (d *Deployer) PrepareRollback(ctx context.Context, deployID string) (store.Deploy, error) {
	target, err := d.Store.GetDeploy(deployID)
	if err != nil {
		return store.Deploy{}, err
	}
	if target.Image == "" {
		return store.Deploy{}, ErrImagePruned
	}
	if ok, err := d.Runner.ImageExists(ctx, target.Image); err != nil {
		return store.Deploy{}, err
	} else if !ok {
		return store.Deploy{}, ErrImagePruned
	}
	if _, err := d.Store.DeployService(target); errors.Is(err, store.ErrNotFound) {
		return store.Deploy{}, ErrServiceDeleted
	} else if err != nil {
		return store.Deploy{}, err
	}
	// ponytail: a prune running between the read above and this insert can
	// remove the image; Execute then fails the deploy at container start.
	// Once inserted, the starting row keeps its image safe from prune.
	// The target's env and config snapshots come along: a rollback restores the whole deploy.
	return d.Store.CreateDeploy(store.Deploy{ProjectID: target.ProjectID, ServiceID: target.ServiceID, Config: target.Config, PreviewID: target.PreviewID, Ref: target.Ref, Commit: target.Commit, Image: target.Image, Status: "starting", Env: target.Env, PlainEnv: target.PlainEnv})
}

// Execute runs a deploy from Prepare or PreparePreview (build, then release)
// or PrepareRollback (release only), holding its slot's lock.
func (d *Deployer) Execute(ctx context.Context, dep store.Deploy) (store.Deploy, error) {
	if dep.Status == "failed" { // refused while it was prepared
		return dep, errors.New(dep.Error)
	}
	s, err := d.slotOf(dep)
	if err != nil {
		return d.fail(dep, "deploy", err, nil)
	}
	defer d.lock(s.lockKey())()
	// Registered before the state is read, so a stop, teardown or service
	// delete either sees this deploy to cancel it or this deploy sees its state.
	ctx, done := d.track(ctx, s)
	defer done()
	if dep.Status == "building" {
		defer d.pruneBuildLogs(s)
	}
	if s.pv.ID == "" {
		return d.execute(ctx, s, dep)
	}
	ctx, release := d.Writes(ctx, true)
	defer release()
	dep, err = d.execute(ctx, s, dep)
	if CutOff(ctx) {
		d.rest(s)
		if err != nil {
			return d.fail(dep, "deploy", ErrDiskLow, nil)
		}
	}
	return dep, err
}

// execute is Execute with the slot's lock held.
func (d *Deployer) execute(ctx context.Context, s slot, dep store.Deploy) (store.Deploy, error) {
	p := s.p
	if err := d.active(s); err != nil {
		return d.fail(dep, "deploy", err, nil)
	}
	vals, err := d.SecretValues(dep)
	if err != nil {
		return d.fail(dep, "env", err, nil)
	}
	if dep.Status == "building" {
		// ponytail: checked once before the build; a table flushed or deleted
		// during a long build is not noticed by that build (run checks again
		// before the container starts). Upgrade path: recheck after build and
		// fail it, or watch the table while BuildKit runs.
		if err := d.CheckEgress(ctx); err != nil {
			return d.fail(dep, "egress", err, vals)
		}
		if d.DiskLow() {
			return d.fail(dep, "disk", ErrDiskLow, vals)
		}
		tok, err := "", error(nil)
		if d.upload(dep.ID) == "" {
			if tok, err = d.token(ctx, p); err != nil {
				return d.fail(dep, "github token", err, vals)
			}
		}
		if tok != "" {
			// The build log and every later failure redact the token and the
			// base64 Basic credential git sends.
			vals = append(slices.Clip(vals), []byte(tok), []byte(base64.StdEncoding.EncodeToString([]byte("x-access-token:"+tok))))
		}
		res, err := d.build(ctx, s, dep, tok, vals)
		if aerr := d.active(s); aerr != nil {
			// Stopped, torn down or its service deleted during the build: the
			// result is discarded. The image stays recorded on the failed
			// deploy, so the cleanup waiting for this slot removes it.
			dep.Image = res.Image
			return d.fail(dep, "deploy", aerr, vals)
		}
		if err != nil {
			return d.fail(dep, "build", err, vals)
		}
		dep.Image, dep.Commit = res.Image, res.Commit
	}
	if err := d.previewData(ctx, s, dep, vals); err != nil {
		return d.fail(dep, "preview database", err, vals)
	}
	d.waitDatabases(ctx, s)
	return d.release(ctx, s, dep, vals)
}

// build runs the builder, bounded by BuildTimeout, with its output redacted
// into the 0600 log file Prepare created. A panic fails this deploy only: what
// a repo holds must never end the process, and every team's apps with it.
func (d *Deployer) build(ctx context.Context, s slot, dep store.Deploy, tok string, vals [][]byte) (_ build.Result, err error) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("a build panicked", "deploy", dep.ID, "panic", redact(fmt.Sprint(p), vals), "stack", string(debug.Stack()))
			err = errors.New("hanrel ran into an internal error; the server's log has the details")
		}
	}()
	p := s.p
	f, err := os.OpenFile(BuildLogPath(d.DataDir, dep.ID), os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // path is DataDir plus a store generated deploy ID
	if err != nil {
		return build.Result{}, err
	}
	timeout := d.BuildTimeout
	if timeout <= 0 {
		timeout = defaultBuildTimeout
	}
	env, err := d.open(dep.Env)
	if err != nil {
		return build.Result{}, errors.Join(err, f.Close())
	}
	ctx, release := d.Writes(ctx, s.pv.ID != "")
	defer release()
	bctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out := &lastOutput{}
	w := secrets.Redactor(io.MultiWriter(out, &cappedWriter{w: f, left: maxBuildLog}), vals)
	if name := dep.Config.NextCacheRedis; name != "" && env[nextRedisKey] == "" {
		_, _ = fmt.Fprintf(w, "hanrel: nextCacheRedis: the service has no link to a Redis %s with its URL or password, so the Next.js cache stays on disk\n", name)
	}
	want := ""
	switch {
	case dep.Commit != "":
		want = dep.Commit // a preview's pushed SHA, or the commit a release read hanrel.yaml from
	case p.GitHubRepoID != 0 && shaRe.MatchString(dep.Ref):
		want = dep.Ref // a deploy from GitHub names its commit; build exactly that
	}
	fetch := ""
	if s.pv.Fork {
		fetch = dep.Ref // refs/pull/<n>/head of the base repo, from PreparePreview
	}
	res, err := d.Builder.Build(bctx, build.Request{
		Dir: d.upload(dep.ID), RepoURL: p.RepoURL, Ref: dep.Ref, FetchRef: fetch, GitToken: tok, WantCommit: want, RootDir: dep.Config.RootDir, Dockerfile: dep.Config.Dockerfile,
		Static: s.svc.Type == store.TypeStatic, PublishDir: dep.Config.PublishPath, HasCommand: len(dep.Config.Command) > 0, Port: dep.Config.Port, ImageTag: "hanrel/" + p.Name + ":" + dep.ID,
		Env: env, CacheKey: cacheKey(d.Key, p.ID), SecretsHash: secretsHash(d.Key, p.ID, env),
		ActionKey: actionKey(d.Key, s.svc.ID, s.pv.ID),
		Scope:     s.scope(dep), Log: w,
	})
	if err != nil && errors.Is(bctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		err = fmt.Errorf("timed out after %v: %w", timeout, err)
	}
	werr := w.Close()
	if errors.Is(err, build.ErrBuildx) {
		// out is redacted already. Of a fork build that had env the error, which a
		// public check run shows, says nothing the build printed: that could be a
		// value transformed past the redactor (see ghsync's failureSummary).
		why := ""
		if bctx.Err() == nil && (!s.pv.Fork || !HasSecrets(dep)) {
			why = build.Reason(string(out.b))
		}
		if why != "" {
			why += ": "
		}
		err = fmt.Errorf("%s%w; for the build log: hanrel logs %s --build", why, err, dep.ID)
	}
	if err != nil && CutOff(ctx) {
		err = ErrDiskLow
	}
	return res, errors.Join(err, werr, f.Close())
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// token is the GitHub read token for p's build, "" when p is not linked or
// no Tokens func is set.
func (d *Deployer) token(ctx context.Context, p store.Project) (string, error) {
	if d.Tokens == nil || p.GitHubRepoID == 0 {
		return "", nil
	}
	return d.Tokens(ctx, p)
}

// subkey derives a 32-byte HMAC key from the master key with HKDF-SHA256, one
// per use (info), so the AES-GCM master key is never used as an HMAC key and
// the two HMACs never share a key.
func subkey(key []byte, info string) []byte {
	k, err := hkdf.Key(sha256.New, key, nil, info, 32)
	if err != nil {
		panic(err) // only for a keyLength past 255*32
	}
	return k
}

// cacheKey names a project's build caches and layers: the first 32 hex chars
// of HMAC-SHA256(cache subkey, "hanrel-cache-key\x00" + project ID). Any repo
// Dockerfile or railpack.json can name an arbitrary cache mount id or layer
// variable, so cross-project cache isolation rests on this value being
// unguessable to other tenants; a plain project ID is not.
func cacheKey(key []byte, projectID string) string {
	m := hmac.New(sha256.New, subkey(key, "hanrel cache key v1"))
	_, _ = io.WriteString(m, "hanrel-cache-key\x00"+projectID) // hash writes never fail
	return hex.EncodeToString(m.Sum(nil))[:32]
}

// secretsHash is the layer invalidation value for a build's env: hex
// HMAC-SHA256 under a subkey of the master key, never a plain hash, so it
// says nothing about the values to anyone without the master key.
func secretsHash(key []byte, projectID string, env map[string]string) string {
	m := hmac.New(sha256.New, subkey(key, "hanrel secrets hash v1"))
	_, _ = io.WriteString(m, "hanrel-secrets-hash\x00"+projectID) // hash writes never fail
	for _, k := range slices.Sorted(maps.Keys(env)) {
		_, _ = io.WriteString(m, k+"\x00"+env[k]+"\x00")
	}
	return hex.EncodeToString(m.Sum(nil))
}

// fail marks dep failed with a redacted error and returns that error. step says
// what failed, "" when err does.
func (d *Deployer) fail(dep store.Deploy, step string, err error, vals [][]byte) (store.Deploy, error) {
	msg := err.Error()
	if step != "" {
		msg = step + ": " + msg
	}
	msg = redact(msg, vals)
	for _, whole := range []error{ErrPaused, ErrDiskLow} {
		if errors.Is(err, whole) {
			msg = whole.Error()
		}
	}
	dep.Status, dep.Error = "failed", msg
	if uerr := d.Store.UpdateDeploy(dep); uerr != nil {
		msg += "; record failure: " + uerr.Error()
	}
	return dep, errors.New(msg)
}

// CheckEgress checks the policy before a build or a container start, a
// database's included (data.Manager.Egress). Why it is
// not in place names tables, networks and commands of the server, and what
// comes back from here is stored on deploys and runs and shown to teams, on
// GitHub even to the public: the reason goes to the log, they get ErrPaused.
func (d *Deployer) CheckEgress(ctx context.Context) error {
	if d.Egress == nil {
		return nil
	}
	err := d.Egress(ctx)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		slog.Error("egress check: build or container start refused", "err", err)
		return ErrPaused
	}
	return nil
}

// run starts dep's container.
func (d *Deployer) run(ctx context.Context, s slot, dep store.Deploy) (runtime.Container, error) {
	spec, err := d.spec(ctx, s, dep)
	if err != nil {
		return runtime.Container{}, err
	}
	return d.Runner.Run(ctx, spec)
}

// spec decrypts dep's env snapshot, ensures the slot's network, checks the
// egress policy, and returns the container to start right after.
func (d *Deployer) spec(ctx context.Context, s slot, dep store.Deploy) (runtime.RunSpec, error) {
	p := s.p
	env, err := d.open(dep.Env)
	if err != nil {
		return runtime.RunSpec{}, err
	}
	c := dep.Config
	if c.Port != 0 {
		env["PORT"] = strconv.Itoa(c.Port)
	}
	if err := d.Runner.EnsureNetwork(ctx, s.network()); err != nil {
		return runtime.RunSpec{}, err
	}
	if err := d.CheckEgress(ctx); err != nil {
		return runtime.RunSpec{}, err
	}
	if err := d.diskFor(s.pv.ID); err != nil {
		return runtime.RunSpec{}, err
	}
	// CapAdd stays unset: the runtime drops every capability.
	spec := runtime.RunSpec{
		Name:       containerFor(p, dep),
		Image:      dep.Image,
		Network:    s.network(),
		Entrypoint: c.Command,
		Env:        env,
		Labels:     map[string]string{"hanrel.deploy": dep.ID, "hanrel.service": s.svc.ID},
		Limits:     limits(c),
		StopGrace:  time.Duration(c.DrainSeconds) * time.Second,

		CacheVolume: s.nextCache(),
		Project:     p.Name,
		Routed:      d.Router.Routes,
	}
	if store.Public(s.svc.Type) {
		spec.Port = c.Port // published on loopback for the proxy; nothing else is
	}
	// The name on the project network. Both containers of a deploy's overlap
	// carry it: a connection to the one that is not listening is refused at
	// once, and clients try the next address.
	// A replaced deploy, awake for its per-push URL, has none: the name is
	// its successor's.
	if s.svc.Type != store.TypeWorker && s.svc.Type != store.TypeCron && dep.Status != "superseded" {
		spec.Aliases = []string{s.svc.Name}
	}
	if c.DiskPath != "" {
		spec.Volume = &runtime.Volume{Name: s.disk(), Path: c.DiskPath}
	}
	return spec, nil
}

// waitHealthy waits until dep's container c serves (or, for a worker, stays up).
func (d *Deployer) waitHealthy(ctx context.Context, s slot, dep store.Deploy, c runtime.Container) error {
	switch s.svc.Type {
	case store.TypeWorker:
		return d.Runner.WaitUp(ctx, c.ID, workerUp)
	case store.TypePrivate:
		return d.Runner.WaitPort(ctx, c.ID, s.network(), dep.Config.Port, dep.Config.HealthPath, net.JoinHostPort(s.svc.Name, strconv.Itoa(dep.Config.Port)), healthTimeout)
	}
	return d.Runner.WaitHealthy(ctx, c.Addr, dep.Config.HealthPath, d.visitor(s, dep), healthTimeout)
}

// visitor is who asks dep in its health check: somebody at its own host, a
// preview's branch host, or the per-push host once a newer push replaced it,
// through the proxy.
func (d *Deployer) visitor(s slot, dep store.Deploy) runtime.Visitor {
	v := runtime.Visitor{Proto: "http"}
	if d.TLS {
		v.Proto = "https"
	}
	if hosts := d.hosts(s, dep); dep.Status == "superseded" && len(hosts) > 1 {
		v.Host = hosts[1]
	} else if len(hosts) > 0 {
		v.Host = hosts[0]
	}
	return v
}

// limits are the runtime's defaults with c's overrides.
func limits(c store.ServiceConfig) *runtime.Limits {
	l := runtime.DefaultLimits
	if c.CPUMillis > 0 {
		l.NanoCPUs = c.CPUMillis * 1e6
	}
	if c.MemoryMB > 0 {
		l.MemoryBytes = c.MemoryMB << 20
	}
	if c.PIDs > 0 {
		l.PIDs = c.PIDs
	}
	return &l
}

// release starts dep's image, waits for health, routes to it, and retires the
// previous live deploy of the slot (a preview's per-push host of that one
// then answers the retired page). The caller holds the slot lock.
func (d *Deployer) release(ctx context.Context, s slot, dep store.Deploy, vals [][]byte) (store.Deploy, error) {
	p := s.p
	dep.Status = "starting"
	if err := d.Store.UpdateDeploy(dep); err != nil {
		return d.fail(dep, "record", err, vals)
	}
	if s.pv.ID != "" && store.Public(s.svc.Type) {
		// The per-push host is claimed for good before it is ever routed.
		l, err := DeployLabel(ServiceLabel(p, s.svc), dep.ID)
		if err == nil {
			err = d.Store.ClaimRoute(store.Route{Host: l, ProjectID: p.ID, PreviewID: s.pv.ID, DeployID: dep.ID})
		}
		if err != nil {
			return d.fail(dep, "route", err, vals)
		}
	}
	if s.svc.Type != store.TypeCron {
		defer d.keepAwake(ctx, s, dep.Config.DiskPath != "")()
	}
	prev, err := d.live(s)
	hasPrev := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return d.fail(dep, "record", err, vals)
	}
	if s.svc.Type == store.TypeCron {
		// Nothing runs until the schedule says so; a run going on keeps the
		// image it started with.
		if err := d.Store.PromoteDeploy(dep.ID, prev.ID); err != nil { // prev.ID is "" without one
			return d.fail(dep, "record", err, vals)
		}
		dep.Status = "live"
		d.prune(ctx, s, dep)
		return dep, nil
	}
	// Two containers must never write one disk: everything that may hold it
	// stops first, and the live one comes back if the new one fails.
	revive := func() {}
	if dep.Config.DiskPath != "" {
		holds := hasPrev && prev.ContainerID != "" && prev.Config.DiskPath != ""
		if holds {
			for _, h := range d.hosts(s, prev) {
				d.Router.SetDown(h)
			}
			revive = func() {
				if ctx.Err() != nil {
					return // shutting down (Restore brings it back), the service or preview is going away, or the disk is low (see rest)
				}
				if err := d.bringUp(ctx, s, prev); err != nil {
					slog.Error("bring back the live deploy after a failed one", "deploy", prev.ID, "err", err)
				}
			}
		}
		if err := d.freeDisk(ctx, s, dep.ID); err != nil {
			revive()
			return d.fail(dep, "stop the old container", err, vals)
		}
		if holds {
			prev.ContainerID, prev.Addr = "", ""
		}
	}
	c, err := d.run(ctx, s, dep) // Run removes its own container on error
	if err != nil {
		err = d.startFailure(ctx, s, dep, runtime.Container{}, vals, err)
		revive()
		return d.fail(dep, "", err, vals)
	}
	stopNew := func() {
		if err := d.Runner.Stop(context.WithoutCancel(ctx), c.ID); err != nil {
			slog.Warn("stop failed deploy container", "deploy", dep.ID, "err", err)
			return // it may still hold the disk; the next deploy or restart stops it first
		}
		revive()
	}
	dep.ContainerID, dep.Addr = c.ID, c.Addr
	if err := d.Store.UpdateDeploy(dep); err != nil {
		stopNew()
		return d.fail(dep, "record", err, vals)
	}
	if err := d.waitHealthy(ctx, s, dep, c); err != nil {
		err = d.startFailure(ctx, s, dep, c, vals, err) // before the container goes
		stopNew()
		return d.fail(dep, "", err, vals)
	}

	prevAsleep := false
	if prev, prevAsleep, err = d.switchTo(s, dep, prev); err != nil {
		stopNew()
		return d.fail(dep, "record", err, vals)
	}
	dep.Status = "live"

	// The old container is stopped only once the store agrees the new one is
	// live, so a failure above never leaves the project with nothing running.
	if hasPrev && prev.ContainerID != "" && prev.ContainerID != c.ID {
		stopOld := func(ctx context.Context) {
			if err := d.stopReplaced(ctx, s, prev); err != nil {
				slog.Warn("stop superseded container", "deploy", prev.ID, "err", err)
			}
		}
		// drains.Go runs under mu, so it either happens before WaitDrains
		// sets closed (and Wait sees it) or not at all.
		d.mu.Lock()
		drain := d.DrainDelay > 0 && !d.closed
		if drain {
			closing := d.closingLocked()
			d.drains.Go(func() {
				if prevAsleep { // no request to finish, and its URL waits for the stop
					stopOld(context.Background())
					return
				}
				d.drain(closing, prev, stopOld)
			})
		}
		d.mu.Unlock()
		if !drain {
			stopOld(context.WithoutCancel(ctx))
		}
	}
	d.prune(ctx, s, dep)
	return dep, nil
}

// switchTo makes dep live and routes to it, in place of prev (zero without
// one). It returns prev as it is now (a request may have woken it, into
// another container, while dep was starting) and whether it was asleep.
func (d *Deployer) switchTo(s slot, dep, prev store.Deploy) (store.Deploy, bool, error) {
	g := d.group(s.group())
	g.mu.Lock()
	defer g.mu.Unlock()
	if prev.ID != "" {
		var err error
		if prev, err = d.Store.GetDeploy(prev.ID); err != nil {
			return prev, false, err
		}
	}
	// One transaction, so a crash can never leave the service with no live deploy.
	if err := d.Store.PromoteDeploy(dep.ID, prev.ID); err != nil {
		return prev, false, err
	}
	asleep := g.asleep
	for _, h := range d.hosts(s, dep) {
		d.Router.Set(h, dep.Addr)
	}
	g.asleep, g.halted, g.frozen = false, false, false
	g.parked.Store(false)
	if prev.ID != "" {
		// Its per-push URL goes on being served by its container, until
		// stopReplaced; without one, from now on by the next request's wake.
		d.keepURL(s, prev, asleep || prev.ContainerID == "")
	}
	return prev, asleep, nil
}

// freeDisk stops every container of the slot that may still mount its disk,
// but except's: the live one, one that is draining, and one an earlier stop
// failed on.
func (d *Deployer) freeDisk(ctx context.Context, s slot, except string) error {
	deps, err := d.Store.ListServiceDeploys(s.svc.ID, s.pv.ID)
	if err != nil {
		return err
	}
	for _, x := range deps {
		if x.ID == except || x.ContainerID == "" || x.Config.DiskPath == "" {
			continue
		}
		if err := d.Runner.Stop(ctx, x.ContainerID); err != nil { // one already gone is not an error
			return fmt.Errorf("deploy %s holds the disk: %w", x.ID, err)
		}
		x.ContainerID, x.Addr = "", ""
		if err := d.Store.UpdateDeploy(x); err != nil {
			return err
		}
	}
	return nil
}

// drain lets a replaced container finish: DrainDelay, then its open requests
// for up to its DrainSeconds, then stop (SIGTERM with its grace). closing cuts
// the waits short.
func (d *Deployer) drain(closing <-chan struct{}, prev store.Deploy, stop func(context.Context)) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-closing:
			cancel()
		case <-ctx.Done():
		}
	}()
	select {
	case <-time.After(d.DrainDelay):
	case <-ctx.Done():
	}
	if prev.Addr != "" {
		limit := time.Duration(prev.Config.DrainSeconds) * time.Second
		if limit == 0 {
			limit = defaultDrain
		}
		wctx, done := context.WithTimeout(ctx, limit)
		if err := d.Router.WaitIdle(wctx, prev.Addr); err != nil && ctx.Err() == nil {
			slog.Info("replaced container still has open requests, stopping it anyway", "deploy", prev.ID, "after", limit)
		}
		done()
	}
	if ctx.Err() == nil {
		stop(context.Background()) // bounded by the container's own grace
		return
	}
	sctx, done := context.WithTimeout(context.Background(), shutdownDrain)
	defer done()
	stop(sctx)
}

// prune keeps the images of the newest keepImages (keepPreviewImages for a
// preview) distinct images of the slot that went live (live or superseded
// deploys) plus the live one, removes every other
// image (failed deploys' included), and clears Image on their deploys so
// Rollback reports ErrImagePruned. Failed deploys and rollback rows that
// reuse an image take no slot. The caller holds the slot lock, so other
// building or starting deploys are queued (a rollback from PrepareRollback
// carries its image already): their images are kept too. Other slots'
// deploys are never looked at.
func (d *Deployer) prune(ctx context.Context, s slot, live store.Deploy) {
	all, err := d.Store.ListServiceDeploys(s.svc.ID, s.pv.ID)
	if err != nil {
		return
	}
	n := keepImages
	if s.pv.ID != "" {
		n = keepPreviewImages
	}
	keep := map[string]bool{}
	for _, x := range all {
		if len(keep) == n {
			break
		}
		if x.Image != "" && (x.Status == "live" || x.Status == "superseded") {
			keep[x.Image] = true
		}
	}
	keep[live.Image] = true
	for _, x := range all {
		if x.Image != "" && (x.Status == "building" || x.Status == "starting") {
			keep[x.Image] = true
		}
	}
	for i, x := range all {
		if x.Image != "" && !keep[x.Image] && s.pv.ID != "" {
			all[i] = d.dropReplaced(ctx, s, x, d.Router.SetRetired)
		}
	}
	removed := map[string]bool{}
	for _, x := range all {
		if x.Image == "" || keep[x.Image] {
			continue
		}
		if !removed[x.Image] {
			if err := d.Runner.RemoveImage(ctx, x.Image); err != nil {
				slog.Warn("prune image", "image", x.Image, "err", err)
				continue
			}
			removed[x.Image] = true
		}
		x.Image = ""
		if err := d.Store.UpdateDeploy(x); err != nil {
			slog.Warn("record pruned image", "deploy", x.ID, "err", err)
		}
	}
}

// Rollback redeploys the image of deployID as a new deploy, without building.
func (d *Deployer) Rollback(ctx context.Context, deployID string) (store.Deploy, error) {
	dep, err := d.PrepareRollback(ctx, deployID)
	if err != nil {
		return store.Deploy{}, err
	}
	return d.Execute(ctx, dep)
}

// Restore is RestoreProduction and then its previews.
func (d *Deployer) Restore(ctx context.Context) error {
	previews, err := d.RestoreProduction(ctx)
	return errors.Join(err, previews(ctx))
}

// RestoreProduction brings every live production deploy back after a restart:
// its container is rerun if not running, then routed once healthy (or once
// the health check gives up). Services that sleep stay asleep (sleep.go). They restore concurrently, at most
// restoreParallel at a time, and each is routed as soon as it is done. Then it
// stops the containers retired or interrupted production deploys and cron
// runs left behind. Everything a restart interrupted is recorded as failed.
// Call it once at startup, before any deploy.
//
// The returned func does the same for previews, and finishes cut off deletes.
// It can take long (a preview that does not come up costs a whole health
// check), so production never waits for it: it may run beside new deploys.
// Until it gets to a preview, its hosts answer 503, unless the preview sleeps:
// a request wakes that one at any time.
func (d *Deployer) RestoreProduction(ctx context.Context) (previews func(context.Context) error, err error) {
	none := func(context.Context) error { return nil }
	var errs []error
	stuck, err := d.Store.InterruptedDeploys()
	errs = append(errs, err)
	for _, x := range stuck {
		// A crash between Run and recording the ID leaves ContainerID empty,
		// but the container carries the deploy's name, and Stop takes either.
		if p, err := d.Store.ProjectByID(x.ProjectID); err == nil && x.ContainerID == "" {
			x.ContainerID = containerFor(p, x)
		}
		x.Status, x.Error = "failed", store.Interrupted
		errs = append(errs, d.Store.UpdateDeploy(x))
	}
	runs, err := d.failInterruptedRuns()
	errs = append(errs, err)
	errs = append(errs, d.dropMissingImages(ctx))
	// Superseded and failed deploys whose stop never ran: the ones above, a
	// crash during the drain, a failed stop.
	retired, err := d.Store.RetiredWithContainer()
	errs = append(errs, err)
	live, err := d.Store.ListLiveDeploys()
	if err != nil {
		return none, errors.Join(append(errs, ErrHostsUnread, err)...)
	}
	// Per-push hosts of replaced preview deploys sleep, or answer the retired
	// page, again.
	routes, err := d.Store.DeployRoutes()
	errs = append(errs, err)
	for _, rt := range routes {
		if x, err := d.Store.GetDeploy(rt.DeployID); err == nil && x.Status == "superseded" {
			if s, err := d.slotOf(x); err == nil {
				d.keepURL(s, x, true)
			} else {
				d.Router.SetRetired(d.previewHost(rt.Host))
			}
		}
	}
	// What sleeps is found first and for previews too: a request wakes it from
	// here on. Everything that is to be restored is down until it is up, and what
	// has no route after that is unknown: no slow app holds that up.
	asleep, err := d.restoreAsleep(ctx, live)
	errs = append(errs, err) // what it could not check is restored instead
	live = slices.DeleteFunc(live, func(x store.Deploy) bool { return asleep[x.ID] })
	for _, x := range live {
		if s, err := d.slotOf(x); err == nil && (s.pv.ID == "" || s.pv.State == "active") {
			for _, h := range d.hosts(s, x) {
				d.Router.SetDown(h)
			}
		}
	}
	d.Router.Started() // not after an error above: then nobody knows the hosts
	part := func(ctx context.Context, preview bool) []error {
		errs := d.restoreAll(ctx, slices.DeleteFunc(slices.Clone(live), func(x store.Deploy) bool { return (x.PreviewID != "") != preview }))
		for _, x := range retired {
			if (x.PreviewID != "") == preview {
				errs = append(errs, d.stopRetired(ctx, x))
			}
		}
		for _, r := range runs {
			if (r.PreviewID != "") == preview {
				errs = append(errs, d.stopInterruptedRun(ctx, r))
			}
		}
		return errs
	}
	errs = append(errs, part(ctx, false)...)
	return func(ctx context.Context) error {
		errs := append(part(ctx, true), d.stopSeeds(ctx, stuck))
		return errors.Join(append(errs, d.resumeDeletes(ctx), d.sweepVolumes(ctx))...)
	}, errors.Join(errs...)
}

// imageMissing is a live deploy's error once its image is gone.
const imageMissing = "its image is not on this server, deploy again"

// dropMissingImages finds the deploys whose image is not on this server, as
// after hanrel.db was moved to another one or an older one was put back. There
// is nothing to roll back to, and a live one that has no container either is
// not live.
func (d *Deployer) dropMissingImages(ctx context.Context) error {
	deps, err := d.Store.DeploysWithImage()
	if err != nil {
		return err
	}
	var errs []error
	gone := map[string]bool{} // by image: rollbacks share one
	for _, x := range deps {
		missing, seen := gone[x.Image]
		if !seen {
			ok, err := d.Runner.ImageExists(ctx, x.Image)
			if err != nil {
				return errors.Join(append(errs, err)...)
			}
			missing = !ok
			gone[x.Image] = missing
		}
		if !missing {
			continue
		}
		if x.Status == "live" {
			if x.ContainerID != "" {
				if c, _, err := d.Runner.Inspect(ctx, x.ContainerID); err != nil || c.ID != "" {
					errs = append(errs, err)
					continue // it can still run
				}
			}
			slog.Error("a live deploy cannot run", "deploy", x.ID, "image", x.Image, "err", imageMissing)
		}
		errs = append(errs, d.loseImage(x))
	}
	return errors.Join(errs...)
}

// loseImage records that the image of x is gone, and that x is not live then.
func (d *Deployer) loseImage(x store.Deploy) error {
	if x.Status == "live" {
		x.Status, x.Error, x.ContainerID, x.Addr = "failed", imageMissing, "", ""
	}
	x.Image = ""
	return d.Store.UpdateDeploy(x)
}

// sweepVolumes removes the scratch volumes whose container is gone (see
// runtime.Volumes). Disks stay, a closed preview's too: at a start only
// hanrel.db says that it is closed, and one that was put back can be older than
// its next push. The box owner sees them (serve's leftovers).
func (d *Deployer) sweepVolumes(ctx context.Context) error {
	_, err := d.Runner.Volumes(ctx)
	return err
}

func (d *Deployer) restoreAll(ctx context.Context, live []store.Deploy) []error {
	var errs []error
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, restoreParallel)
	for _, x := range live {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			if err := d.restore(ctx, x.ID); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("restore deploy %s: %w", x.ID, err))
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return errs
}

// stopRetired stops the container a retired deploy left, and records it. Stop
// tolerates one already gone.
func (d *Deployer) stopRetired(ctx context.Context, x store.Deploy) error {
	if x.PreviewID != "" && x.Status == "superseded" {
		if s, err := d.slotOf(x); err == nil { // a request may be waking it for its per-push URL
			return d.stopReplaced(ctx, s, x)
		}
	}
	if err := d.Runner.Stop(ctx, x.ContainerID); err != nil {
		return fmt.Errorf("stop retired deploy %s: %w", x.ID, err)
	}
	x, err := d.Store.GetDeploy(x.ID) // as it is now: a new deploy's prune may have written it
	if err != nil {
		return err
	}
	x.ContainerID, x.Addr = "", ""
	return d.Store.UpdateDeploy(x)
}

// restore brings deploy id back if it is still live: for a preview, new
// deploys, stops and teardowns may have come first.
func (d *Deployer) restore(ctx context.Context, id string) error {
	x, err := d.Store.GetDeploy(id)
	if err != nil {
		return err
	}
	defer d.lock(runKey(x.ServiceID, x.PreviewID))()
	if x, err = d.Store.GetDeploy(id); err != nil || x.Status != "live" {
		return err
	}
	s, err := d.slotOf(x)
	if err != nil {
		return err
	}
	if s.pv.ID != "" && s.pv.State != "active" {
		// A crash between a stop or teardown and its cleanup: finish it,
		// never route the preview again.
		return d.shutdown(ctx, s, false)
	}
	if s.svc.Type == store.TypeCron {
		return nil // the scheduler starts its runs
	}
	if s.svc.Type == store.TypePrivate {
		// A request may be waking the services around it, and it with them.
		g := d.group(s.group())
		g.mu.Lock()
		defer g.mu.Unlock()
		if x, err = d.Store.GetDeploy(id); err != nil {
			return err
		}
	}
	return d.bringUp(ctx, s, x)
}

// bringUp makes the live deploy x serve again: its container is rerun if it
// is not running, then routed. The caller holds the slot lock.
func (d *Deployer) bringUp(ctx context.Context, s slot, x store.Deploy) error {
	vals, err := d.SecretValues(x)
	if err != nil {
		return err
	}
	var c runtime.Container
	running := false
	if x.ContainerID != "" {
		if c, running, err = d.Runner.Inspect(ctx, x.ContainerID); err != nil {
			return err
		}
	}
	if !running || (c.Addr == "" && store.Public(s.svc.Type)) {
		if x.ContainerID != "" {
			if err := d.Runner.Stop(ctx, x.ContainerID); err != nil { // frees the container name
				return err
			}
		}
		if x.Config.DiskPath != "" {
			if err := d.freeDisk(ctx, s, x.ID); err != nil {
				return err
			}
		}
		d.wakeCompanions(ctx, s.group())
		if c, err = d.run(ctx, s, x); err != nil {
			return errors.New(redact(err.Error(), vals))
		}
	}
	// The live version is routed even if not healthy yet: it may be slow to
	// warm, and a running live container must never be left unrouted.
	if err := d.waitHealthy(ctx, s, x, c); err != nil {
		slog.Warn("restored deploy not healthy, routing anyway", "deploy", x.ID, "err", redact(err.Error(), vals))
	}
	for _, h := range d.hosts(s, x) {
		d.Router.Set(h, c.Addr)
	}
	if c.ID != x.ContainerID || c.Addr != x.Addr {
		x.ContainerID, x.Addr = c.ID, c.Addr
		return d.Store.UpdateDeploy(x)
	}
	return nil
}
