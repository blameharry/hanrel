package build

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/validate"
)

// ScopeKind is what a builder is shared by.
type ScopeKind string

const (
	ScopeTeam    ScopeKind = "team"    // production deploys of one team
	ScopePreview ScopeKind = "preview" // previews of one project
	ScopeFork    ScopeKind = "fork"    // one push of a fork pull request
)

var (
	scopeIDRe     = regexp.MustCompile(`^[a-z0-9_]{1,40}$`)
	scopeInfix    = map[ScopeKind]string{ScopeTeam: "bk", ScopePreview: "bkp", ScopeFork: "bkf"}
	bootstrapWait = 30 * time.Second
)

// Scope names a builder. ID is a team ID, a project ID, or for a fork its
// preview ID and commit (see deploy).
type Scope struct {
	Kind ScopeKind
	ID   string
}

// Name is the builder's container and buildx name: hanrel-bk-<id>,
// hanrel-bkp-<id> or hanrel-bkf-<id>.
func (s Scope) Name() (string, error) {
	infix, ok := scopeInfix[s.Kind]
	if !ok || !scopeIDRe.MatchString(s.ID) {
		return "", fmt.Errorf("%w: builder scope %q/%q: want team, preview or fork and an ID matching %s", validate.ErrInvalid, s.Kind, s.ID, scopeIDRe)
	}
	return "hanrel-" + infix + "-" + s.ID, nil
}

// Builders runs one rootless BuildKit container per scope (see
// docs/privileges.md, Build containers). Team and preview builders start on
// demand and stop once idle; a fork builder, shared by the services of one
// push, is removed, cache and all, when the last build using it releases it.
//
// ponytail: one preview builder per project, so a project's first preview
// build is cold and previews never read production cache. Production never
// reads preview cache; reading the other way would leak production layers
// built with secret mounts into previews.
type Builders struct {
	Runtime  *runtime.Runtime
	ConfDir  string        // <data dir>/buildkit, 0700: buildkitd.toml, subuid, subgid, buildx state
	IdleStop time.Duration // 15 * time.Minute in serve

	mu sync.Mutex
	// ponytail: team and preview entries are never dropped (one per team
	// and project ever built); fork entries go when the fork is removed.
	state map[string]*builderState
}

type builderState struct {
	mu         sync.Mutex // held across start and stop of this builder
	holders    int        // under Builders.mu
	last       time.Time  // last release, under Builders.mu
	registered bool       // with buildx, under mu
}

//go:embed buildkitd.toml.tmpl
var buildkitdToml string

var buildkitdTmpl = template.Must(template.New("buildkitd.toml").Parse(buildkitdToml))

// minSubIDs is the smallest subordinate id range a builder works with:
// steps need uid and gid 65534 (nobody, nogroup).
const minSubIDs = 65536

// WriteConfig writes buildkitd.toml, subuid and subgid into ConfDir (made
// 0700). The files are 0644: the builder's uid 1000 is a hanrel subuid on
// the host and reads them through the bind mounts. With rootless Docker the
// id files are sized from the hanrel user's /etc/subuid and /etc/subgid
// ranges; otherwise (Docker Desktop, --allow-rootful CI) the container has
// the daemon's whole range and 65536 is used.
func (b *Builders) WriteConfig(rootless bool) error {
	if err := os.MkdirAll(b.ConfDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(b.ConfDir, 0o700); err != nil { //nolint:gosec // a directory needs the x bit; 0700 is owner only
		return err
	}
	var toml bytes.Buffer
	if err := buildkitdTmpl.Execute(&toml, struct{ Allow []string }{frontendAllow}); err != nil {
		return err
	}
	files := map[string][]byte{"buildkitd.toml": toml.Bytes()}
	for _, f := range []string{"subuid", "subgid"} {
		n := minSubIDs
		if rootless {
			u, err := user.Current()
			if err != nil {
				return err
			}
			if n, err = subIDCount("/etc/"+f, u.Username, u.Uid); err != nil {
				return err
			}
		}
		// rootlesskit maps step uid 0 to the container's uid 1000, then steps
		// 1.. to these ranges in order: every container id except 0 (hanrel
		// itself) and 1000. 1..999 too, or a 65536 range leaves steps short
		// of 65534 and apt's sandbox fails with setgroups EINVAL.
		files[f] = fmt.Appendf(nil, "user:1:999\nuser:1001:%d\n", n-1000)
	}
	for f, data := range files {
		if err := os.WriteFile(filepath.Join(b.ConfDir, f), data, 0o644); err != nil { //nolint:gosec // read by the builder's subuid; no secrets
			return err
		}
	}
	return nil
}

// subIDCount returns the size of the one range path (/etc/subuid or
// /etc/subgid) gives the user name or uid. None, several, or one smaller
// than minSubIDs is an error: rootlesskit uses a single range.
func subIDCount(path, name, uid string) (int, error) {
	f, err := os.Open(path) //nolint:gosec // G304: /etc/subuid or /etc/subgid
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	var counts []int
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p := strings.Split(strings.TrimSpace(sc.Text()), ":")
		if len(p) != 3 || (p[0] != name && p[0] != uid) {
			continue
		}
		_, err1 := strconv.ParseUint(p[1], 10, 32)
		n, err2 := strconv.Atoi(p[2])
		if err1 != nil || err2 != nil {
			return 0, fmt.Errorf("%s: bad line %q", path, sc.Text())
		}
		counts = append(counts, n)
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	switch {
	case len(counts) == 0:
		return 0, fmt.Errorf("%s has no range for %s; the builders need one of at least %d (see docs/privileges.md)", path, name, minSubIDs)
	case len(counts) > 1:
		return 0, fmt.Errorf("%s has %d ranges for %s; the builders need exactly one of at least %d (see docs/privileges.md)", path, len(counts), name, minSubIDs)
	case counts[0] < minSubIDs:
		return 0, fmt.Errorf("%s gives %s %d ids; the builders need at least %d (see docs/privileges.md)", path, name, counts[0], minSubIDs)
	}
	return counts[0], nil
}

// env is the docker CLI environment for builder commands: buildx keeps its
// builder list in ConfDir, never in the hanrel user's ~/.docker.
func (b *Builders) env() []string {
	return append(childEnv(false, ""), "BUILDX_CONFIG="+filepath.Join(b.ConfDir, "buildx"))
}

func (b *Builders) get(name string) *builderState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.getLocked(name)
}

// hold is get plus one holder, in one step: remove drops an entry nobody
// holds, and a holder on a dropped entry would not be seen by the next one.
func (b *Builders) hold(name string) *builderState {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.getLocked(name)
	st.holders++
	return st
}

func (b *Builders) getLocked(name string) *builderState {
	if b.state == nil {
		b.state = map[string]*builderState{}
	}
	st := b.state[name]
	if st == nil {
		st = &builderState{last: time.Now()}
		b.state[name] = st
	}
	return st
}

// Acquire starts (or reuses) s's builder, registers it with buildx once,
// waits for `docker buildx inspect --bootstrap`, and returns the buildx name
// plus release. The builder is never idle stopped between Acquire and
// release; release may be called more than once. For a fork scope the last
// release removes the builder (buildx entry, container and state volume),
// even when ctx is already cancelled.
func (b *Builders) Acquire(ctx context.Context, s Scope, log io.Writer) (name string, release func(), err error) {
	if name, err = s.Name(); err != nil {
		return "", nil, err
	}
	st := b.hold(name)
	var once sync.Once
	release = func() {
		once.Do(func() {
			b.mu.Lock()
			st.holders--
			st.last = time.Now()
			b.mu.Unlock()
			if s.Kind == ScopeFork {
				rctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				if err := b.remove(rctx, name); err != nil {
					slog.Warn("remove fork builder", "builder", name, "err", err)
				}
			}
		})
	}
	if err := b.start(ctx, st, name, log); err != nil {
		release()
		return "", nil, err
	}
	return name, release, nil
}

// remove deletes builder name, unless a build holds it: its buildx entry, its
// container and state volume, and its state entry. An Acquire that comes in
// meanwhile waits for st.mu and starts it afresh.
func (b *Builders) remove(ctx context.Context, name string) error {
	st := b.get(name)
	st.mu.Lock()
	defer st.mu.Unlock()
	b.mu.Lock()
	held := st.holders > 0
	b.mu.Unlock()
	if held {
		return nil
	}
	var errs []error
	if out, err := b.docker(ctx, "buildx", "rm", name); err != nil && !strings.Contains(out, "no builder") {
		errs = append(errs, fmt.Errorf("buildx rm %s: %w: %s", name, err, lastLine(out)))
	}
	errs = append(errs, b.Runtime.RemoveBuilder(ctx, name))
	b.mu.Lock()
	if st.holders == 0 && b.state[name] == st {
		delete(b.state, name)
	}
	b.mu.Unlock()
	st.registered = false
	return errors.Join(errs...)
}

// Remove removes s's builder with its whole cache. A build that holds it is an
// error: cancel it and wait first.
func (b *Builders) Remove(ctx context.Context, s Scope) error {
	name, err := s.Name()
	if err != nil {
		return err
	}
	if err := b.remove(ctx, name); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if st := b.state[name]; st != nil && st.holders > 0 {
		return fmt.Errorf("build container %s is still in use", name)
	}
	return nil
}

// Cleanup removes every fork builder (container, state volume, buildx
// entry) a crash left behind. serve calls it before the API listens.
func (b *Builders) Cleanup(ctx context.Context) error {
	names, err := b.Runtime.BuilderLeftovers(ctx, string(ScopeFork))
	if err != nil {
		return err
	}
	out, err := b.docker(ctx, "buildx", "ls", "--format", "{{.Name}}")
	if err != nil {
		return fmt.Errorf("buildx ls: %w: %s", err, lastLine(out))
	}
	for _, n := range strings.Fields(out) {
		if strings.HasPrefix(n, "hanrel-"+scopeInfix[ScopeFork]+"-") && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	var errs []error
	for _, n := range names {
		errs = append(errs, b.remove(ctx, n))
	}
	return errors.Join(errs...)
}

func (b *Builders) start(ctx context.Context, st *builderState, name string, log io.Writer) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	_, _ = fmt.Fprintf(log, "hanrel: build container %s\n", name)
	err := b.Runtime.StartBuilder(ctx, runtime.BuilderSpec{
		Name: name, Image: buildkitImage,
		ConfigFile: filepath.Join(b.ConfDir, "buildkitd.toml"),
		SubUIDFile: filepath.Join(b.ConfDir, "subuid"),
		SubGIDFile: filepath.Join(b.ConfDir, "subgid"),
	})
	if err != nil {
		return err
	}
	if !st.registered {
		if _, err := b.docker(ctx, "buildx", "inspect", name); err != nil {
			if out, err := b.docker(ctx, "buildx", "create", "--name", name, "--driver", "remote", "docker-container://"+name); err != nil {
				return fmt.Errorf("buildx create %s: %w: %s", name, err, out)
			}
		}
		st.registered = true
	}
	deadline := time.Now().Add(bootstrapWait)
	for {
		bctx, cancel := context.WithDeadline(ctx, deadline)
		out, err := b.docker(bctx, "buildx", "inspect", "--bootstrap", name)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return fmt.Errorf("builder %s not ready within %v: %w: %s", name, bootstrapWait, errors.Join(err, ctx.Err()), lastLine(out))
		}
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// docker runs the docker CLI with the builders' environment.
func (b *Builders) docker(ctx context.Context, args ...string) (string, error) {
	//nolint:gosec // G204: fixed binary, no shell; args are literals and a builder name that matched Scope.Name.
	cmd := exec.CommandContext(ctx, "docker", args...)
	var out bytes.Buffer
	cmd.Env, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = b.env(), &out, &out, waitDelay
	err := cmd.Run()
	return out.String(), err
}

// Run stops builders that have had no holder for IdleStop, checking every
// minute (or every IdleStop, if shorter), until ctx ends. A running builder
// this process has not used yet (left by an earlier serve) counts as idle
// from when Run first sees it.
func (b *Builders) Run(ctx context.Context) {
	t := time.NewTicker(min(time.Minute, b.IdleStop))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			b.stopIdle(ctx)
		}
	}
}

func (b *Builders) stopIdle(ctx context.Context) {
	names, err := b.Runtime.Builders(ctx, "")
	if err != nil {
		slog.Warn("builders idle check", "err", err)
		return
	}
	for _, name := range names {
		if strings.HasPrefix(name, "hanrel-"+scopeInfix[ScopeFork]+"-") {
			continue // removed on release, never idle stopped
		}
		st := b.get(name)
		// st.mu first: an Acquire that took a hold before the check below
		// keeps it running; one after it waits for st.mu and starts it again.
		st.mu.Lock()
		b.mu.Lock()
		idle := st.holders == 0 && time.Since(st.last) >= b.IdleStop
		b.mu.Unlock()
		if idle {
			if err := b.Runtime.StopBuilder(ctx, name); err != nil && ctx.Err() == nil {
				slog.Warn("builders idle stop", "builder", name, "err", err)
			}
		}
		st.mu.Unlock()
	}
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return s[strings.LastIndexByte(s, '\n')+1:]
}
