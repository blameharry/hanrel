// Package build fetches a validated git ref into a throwaway directory and
// builds it with docker buildx.
package build

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/validate"
)

var (
	// dockerTagRe is the tag part of hanrel/<project>:<tag>.
	dockerTagRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	// cacheKeyRe is the per-project cache key, the only thing that names a cache mount.
	cacheKeyRe = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)
	commitRe   = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// checkImageTag allows hanrel/<project>:<tag> where <project> passes
// validate.ProjectName and <tag> is a docker tag.
func checkImageTag(s string) error {
	name, tag, ok := strings.Cut(strings.TrimPrefix(s, "hanrel/"), ":")
	if !strings.HasPrefix(s, "hanrel/") || !ok || validate.ProjectName(name) != nil || !dockerTagRe.MatchString(tag) {
		return fmt.Errorf("%w: image tag: must be hanrel/<project>:<tag>", validate.ErrInvalid)
	}
	return nil
}

// waitDelay bounds how long Wait waits for output pipes after the process
// exits or is killed, so a grandchild holding them cannot block a build.
const waitDelay = 5 * time.Second

// Request names what to build. ImageTag is set by the caller (hanrel/<project>:<deployID>).
type Request struct {
	RepoURL, Ref, ImageTag string
	// Dir is an unpacked upload (Unpack) to build in place of a git ref: the
	// repo's fields are not used then, and the Result has no Commit. Build never
	// removes it.
	Dir string
	// GitToken is an installation token for RepoURL ("" for public repos). It
	// only ever reaches the git fetch child, in its env (gitAuthEnv): never
	// argv, URLs, .git, build secrets, the planner or the image.
	GitToken string
	// FetchRef is what to fetch; "" means Ref. For fork PRs: refs/pull/<n>/head.
	// It requires WantCommit.
	FetchRef string
	// WantCommit (40 hex), when set, must equal the fetched HEAD, or Build
	// fails before anything is detected or built.
	WantCommit string
	// RootDir is the build context, a directory of the repo ("" is its root;
	// a package of a workspace is built from the workspace's directory),
	// and Dockerfile a path below it ("" detects how to build).
	RootDir, Dockerfile string
	// Static builds a static site whatever the repo looks like, served from
	// PublishDir, a path below RootDir ("" is found, see detectStatic).
	Static     bool
	PublishDir string
	// HasCommand: the service has a command of its own, so the image needs none.
	// Port is where the app has to listen, 0 for a worker or cron job; it is only
	// used in what hanrel says.
	HasCommand  bool
	Port        int
	Env         map[string]string // decrypted; keys pass validate.EnvKey; never written to disk
	CacheKey    string            // ^[a-z0-9_-]{1,64}$, deploy's per-project HMAC (unguessable, not the project ID)
	SecretsHash string            // hex HMAC from deploy, changes when any env value changes
	ActionKey   string            // base64 of 32 bytes; Next.js builds get it as NEXT_SERVER_ACTIONS_ENCRYPTION_KEY unless Env sets that
	Scope       Scope             // whose builder runs the build (used when Builder.Builders is set)
	Log         io.Writer
}

// Result is the built image tag and the commit it was built from.
type Result struct{ Image, Commit string }

// Builder builds images. AllowLocal is only set by tests; there is no CLI flag.
type Builder struct {
	Resolve    validate.Resolver
	AllowLocal bool
	Runtime    *runtime.Runtime // nil: Railpack repos fail with ErrNoBuildPlan
	// WorkDir holds each build's temp dir (serve: <data dir>/builds, 0700).
	// It must be a path rootless dockerd sees too: the planner bind-mounts the
	// checkout, so a PrivateTmp /tmp would not work. Empty: os.TempDir (tests).
	WorkDir string
	// Builders runs each build in its scope's rootless BuildKit container.
	// nil: the daemon's default builder (tests and dev only).
	Builders *Builders
	// GitCAFile is a CA bundle git trusts. Tests only, and only honoured with
	// AllowLocal: the fake GitHub's self-signed cert.
	GitCAFile string

	keepTmp func(dir string) // tests only: sees the temp dir just before removal

	plannerMu sync.Mutex // one planner image build at a time
	plannerID string     // image ID of this process's planner build, under plannerMu
}

// Build validates r, fetches r.Ref at depth 1 into a fresh temp dir, and runs
// docker buildx build --load. The temp dir is removed on every path.
func (b *Builder) Build(ctx context.Context, r Request) (Result, error) {
	if err := checkImageTag(r.ImageTag); err != nil {
		return Result{}, err
	}
	if !cacheKeyRe.MatchString(r.CacheKey) {
		return Result{}, fmt.Errorf("%w: cache key: must match [a-z0-9_-]{1,64}", validate.ErrInvalid)
	}
	var from source
	var err error
	if r.Dir == "" {
		if from, err = b.source(ctx, r); err != nil {
			return Result{}, err
		}
	}
	for _, p := range []string{r.RootDir, r.Dockerfile, r.PublishDir} {
		if p == "" {
			continue
		}
		if err := validate.RepoPath(p); err != nil {
			return Result{}, err
		}
	}
	log := r.Log
	if log == nil {
		log = io.Discard
	}

	tmp, err := b.mkTemp(tmpPrefix + "build-")
	if err != nil {
		return Result{}, err
	}
	defer func() {
		if b.keepTmp != nil {
			b.keepTmp(tmp)
		}
		_ = os.RemoveAll(tmp)
	}()
	// HOME is an empty sibling of the checkout, never the checkout itself:
	// a repo shipping its own .gitconfig must not become git's global config.
	// No secret is ever written here: hanrel can be killed at any moment, and
	// then nothing removes tmp before the next start (SweepWorkDir).
	home, src := filepath.Join(tmp, "home"), filepath.Join(tmp, "src")
	for _, d := range []string{home, src} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return Result{}, err
		}
	}
	commit := ""
	if r.Dir != "" {
		src = r.Dir
	} else if commit, err = b.checkout(ctx, r, from, src, home, log); err != nil {
		return Result{}, err
	}

	repo := src
	if r.RootDir != "" {
		if src, err = inRepo(src, r.RootDir, true); err != nil {
			return Result{}, err
		}
	}
	var d Detected
	if r.Static {
		d, err = detectStatic(src, r.PublishDir)
	} else {
		d, err = detect(src, r.Dockerfile)
	}
	if err != nil {
		return Result{}, err
	}
	if src, d, err = inWorkspace(repo, src, r.RootDir, d); err != nil {
		return Result{}, err
	}
	if d.LeftWorkspace {
		_, _ = fmt.Fprintf(log, "hanrel: the workspace has no lockfile, so %s is installed and built without it\n", r.RootDir)
	}
	if d.PM != "" {
		_, _ = fmt.Fprintf(log, "hanrel: detected %s (%s)\n", d.Kind, d.PM)
	} else {
		_, _ = fmt.Fprintf(log, "hanrel: detected %s\n", d.Kind)
	}
	dockerfile, extra := filepath.Join(src, "Dockerfile"), []string(nil)
	switch d.Kind {
	case KindDockerfile:
		if r.Dockerfile != "" {
			dockerfile = filepath.Join(src, filepath.FromSlash(r.Dockerfile))
		}
	case KindNext, KindStatic, KindFunctions:
		// gen sits outside src: the generated files are never in the build context.
		gen := filepath.Join(tmp, "gen")
		if err := os.Mkdir(gen, 0o700); err != nil {
			return Result{}, err
		}
		if d.Kind == KindNext {
			r = r.withActionKey()
			d.Branches = r.Scope.Kind == ScopePreview
		}
		if dockerfile, extra, err = writeGenerated(gen, src, d, r); err != nil {
			return Result{}, err
		}
	case KindRailpack:
		// ponytail: Railpack images run as root in the container (railpack#286),
		// mapped to an unprivileged host uid by rootless Docker with all caps
		// dropped. Upgrade path: a hand-written template for a language when it matters.
		if b.Runtime == nil {
			return Result{}, ErrNoBuildPlan
		}
		if dockerfile, extra, err = b.planRailpack(ctx, tmp, src, r, d.OwnPackages, log); err != nil {
			return Result{}, err
		}
	default:
		return Result{}, ErrNoBuildPlan
	}
	ids, values, err := secretEnv(buildEnv(d.Kind, r.Env, log))
	if err != nil {
		return Result{}, err
	}
	builder, env := "default", childEnv(false, "")
	if b.Builders != nil {
		name, release, err := b.Builders.Acquire(ctx, r.Scope, log)
		if err != nil {
			return Result{}, err
		}
		defer release()
		builder, env = name, b.Builders.env()
	}
	if err := buildx(ctx, log, append(slices.Clip(env), values...), buildxArgs(builder, r.ImageTag, dockerfile, src, ids, extra...)); err != nil {
		if d.LeftWorkspace {
			err = fmt.Errorf("%w (built without its workspace, which has no lockfile: if it needs something installed at the workspace's root, commit your lockfile)", err)
		}
		return Result{}, err
	}
	return Result{Image: r.ImageTag, Commit: commit}, nil
}

// checkout fetches r's ref into src and returns its commit.
func (b *Builder) checkout(ctx context.Context, r Request, from source, src, home string, log io.Writer) (string, error) {
	git := b.git(ctx, r, src, home, log)
	var head bytes.Buffer
	for _, step := range []struct {
		remote bool
		out    io.Writer
		args   []string
	}{
		{false, log, []string{"init", "-q"}},
		{true, log, from.fetchArgs(r.RepoURL)},
		{false, log, []string{"checkout", "-q", "FETCH_HEAD"}},
		{false, &head, []string{"rev-parse", "HEAD"}},
	} {
		if err := git(step.remote, step.out, step.args...); err != nil {
			return "", err
		}
	}
	commit := strings.TrimSpace(head.String())
	if r.WantCommit != "" && commit != r.WantCommit {
		return "", fmt.Errorf("fetched commit %s is not the expected %s", commit, r.WantCommit)
	}
	return commit, nil
}

// source is where a validated request fetches from: the ref, git's pin to the
// checked address, and whether it is a test's local path.
type source struct {
	ref   string
	pin   []string
	local bool
}

func (f source) fetchArgs(repoURL string, extra ...string) []string {
	return fetchArgs(repoURL, f.ref, f.pin, f.local, extra...)
}

// source validates r's refs, URL and token, and pins its host.
func (b *Builder) source(ctx context.Context, r Request) (from source, err error) {
	if err := validate.Ref(r.Ref); err != nil {
		return source{}, err
	}
	from.ref = r.Ref
	if r.FetchRef != "" {
		if err := validate.Ref(r.FetchRef); err != nil {
			return source{}, err
		}
		from.ref = r.FetchRef
	}
	if r.WantCommit != "" && !commitRe.MatchString(r.WantCommit) {
		return source{}, fmt.Errorf("%w: commit: must be 40 lowercase hex chars", validate.ErrInvalid)
	}
	if r.FetchRef != "" && r.WantCommit == "" {
		// A fetch ref (a fork PR head) is never trusted to name the commit.
		return source{}, fmt.Errorf("%w: a fetch ref needs the expected commit", validate.ErrInvalid)
	}
	// Tests only: AllowLocal also lets a local path or the fake GitHub on a
	// loopback IP past the public address check and the pin.
	from.local = b.AllowLocal && filepath.IsAbs(r.RepoURL)
	loopback := b.AllowLocal && loopbackHTTPS(r.RepoURL)
	if !from.local && !strings.HasPrefix(r.RepoURL, "https://") {
		// ponytail: ssh (ssh:// and git@host:path) is refused. OpenSSH reads the
		// hanrel user's ~/.ssh keys and config from the passwd home, so it would
		// offer them to any host a tenant names. Private GitHub repos need no ssh:
		// linking the repo fetches it over https with an installation token.
		return source{}, fmt.Errorf("%w: git url: ssh is not supported, only https repository URLs; to deploy a private GitHub repo, link the GitHub repo to the project", validate.ErrInvalid)
	}
	if r.GitToken != "" && from.local {
		return source{}, fmt.Errorf("%w: git token: only sent to an https repository", validate.ErrInvalid)
	}
	if !from.local && !loopback {
		if err := validate.GitURL(ctx, r.RepoURL, b.Resolve); err != nil {
			return source{}, err
		}
		if from.pin, err = pinArgs(ctx, r.RepoURL, b.Resolve); err != nil {
			return source{}, err
		}
	}
	return from, nil
}

// git returns a runner of git in src with an empty home. Only a remote call
// gets the token, in its env.
func (b *Builder) git(ctx context.Context, r Request, src, home string, log io.Writer) func(remote bool, stdout io.Writer, args ...string) error {
	gitEnv := childEnv(true, home)
	if b.AllowLocal && b.GitCAFile != "" {
		gitEnv = append(gitEnv, "GIT_SSL_CAINFO="+b.GitCAFile)
	}
	// Only the fetch sees the token; checkout and rev-parse never do.
	fetchEnv := gitEnv
	if r.GitToken != "" {
		fetchEnv = append(slices.Clip(gitEnv), gitAuthEnv(r.RepoURL, r.GitToken)...)
	}
	return func(remote bool, stdout io.Writer, args ...string) error {
		env := gitEnv
		if remote {
			env = fetchEnv
		}
		//nolint:gosec // G204: fixed binary, no shell; args are literals plus a URL and ref that passed validate.GitURL/Ref (or an absolute path or loopback URL only when AllowLocal, which only tests set).
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = src, env, stdout, log, waitDelay
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("git %s: %w", args[firstVerb(args)], err)
		}
		return nil
	}
}

// ReadFile returns the regular file name (a hanrel constant) at the root of
// r's commit, and that commit. ok is false when there is none. Only the
// commit's tree and that one file are downloaded, when the server can filter.
// A file over limit bytes is an error.
func (b *Builder) ReadFile(ctx context.Context, r Request, name string, limit int64) (data []byte, commit string, ok bool, err error) {
	if r.Dir != "" {
		data, ok, err := readCapped(r.Dir, name, limit)
		return data, "", ok, err
	}
	from, err := b.source(ctx, r)
	if err != nil {
		return nil, "", false, err
	}
	log := r.Log
	if log == nil {
		log = io.Discard
	}
	tmp, err := b.mkTemp(tmpPrefix + "file-")
	if err != nil {
		return nil, "", false, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	home, src := filepath.Join(tmp, "home"), filepath.Join(tmp, "src")
	for _, d := range []string{home, src} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return nil, "", false, err
		}
	}
	git := b.git(ctx, r, src, home, log)
	var head, entry bytes.Buffer
	if err := git(false, log, "init", "-q"); err != nil {
		return nil, "", false, err
	}
	if err := git(true, log, from.fetchArgs(r.RepoURL, "--filter=blob:none")...); err != nil {
		return nil, "", false, err
	}
	if err := git(false, &head, "rev-parse", "FETCH_HEAD"); err != nil {
		return nil, "", false, err
	}
	commit = strings.TrimSpace(head.String())
	if r.WantCommit != "" && commit != r.WantCommit {
		return nil, "", false, fmt.Errorf("fetched commit %s is not the expected %s", commit, r.WantCommit)
	}
	if err := git(false, &entry, "ls-tree", "FETCH_HEAD", "--", name); err != nil {
		return nil, "", false, err
	}
	fields := strings.Fields(entry.String()) // mode, type, object, name
	if len(fields) == 0 {
		return nil, commit, false, nil
	}
	if len(fields) != 4 || !strings.HasPrefix(fields[0], "100") || !commitRe.MatchString(fields[2]) {
		return nil, "", false, fmt.Errorf("%w: %s: must be a regular file", validate.ErrInvalid, name)
	}
	// The object comes from the server now if the fetch left it out, so this
	// call gets the token and the pin as well.
	out := &limitedBuffer{left: limit}
	args := append(from.config(), "cat-file", "blob", fields[2])
	if err := git(true, out, args...); err != nil {
		if out.over {
			return nil, "", false, fmt.Errorf("%w: %s: larger than %d bytes", validate.ErrInvalid, name, limit)
		}
		return nil, "", false, err
	}
	return out.buf.Bytes(), commit, true, nil
}

// limitedBuffer fails the write that would take it over left bytes. The
// buffer is not embedded: io.Copy would use its ReadFrom and skip the check.
type limitedBuffer struct {
	buf  bytes.Buffer
	left int64
	over bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if int64(len(p)) > l.left {
		l.over = true
		return 0, errors.New("too large")
	}
	l.left -= int64(len(p))
	return l.buf.Write(p)
}

// buildEnv is the env a build gets as BuildKit secrets. Railpack builds get
// none (owner ruling): its frontend would hand every secret to every step,
// dependency install included. The skip is logged by key, never by value.
func buildEnv(kind Kind, env map[string]string, log io.Writer) map[string]string {
	if kind != KindRailpack {
		return env
	}
	keys := slices.DeleteFunc(slices.Sorted(maps.Keys(env)), func(k string) bool { return strings.HasPrefix(k, "HANREL_") }) // hanrel's own: nobody set them
	if len(keys) > 0 {
		_, _ = fmt.Fprintf(log, "hanrel: env vars %s are available to the running app, not during Railpack builds; use a Dockerfile, or a framework hanrel builds itself, if you need build-time env\n", strings.Join(keys, ", "))
	}
	return nil
}

// mkTemp makes a fresh 0700 temp dir under WorkDir (created 0700 if missing).
func (b *Builder) mkTemp(pattern string) (string, error) {
	if b.WorkDir != "" {
		if err := os.MkdirAll(b.WorkDir, 0o700); err != nil {
			return "", err
		}
	}
	return os.MkdirTemp(b.WorkDir, pattern)
}

// SweepWorkDir removes what builds left under dir when hanrel was killed: repo
// checkouts, and from versions before this one env values in plain text. Call
// it before the first build of a process, never while builds run. Anything not
// named hanrel- is not a build's and stays: dir may be a link to somewhere else.
func SweepWorkDir(dir string) (removed int, err error) {
	left, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var errs []error
	for _, e := range left {
		if !strings.HasPrefix(e.Name(), tmpPrefix) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			errs = append(errs, err)
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

// buildxArgs is the one docker argv every path uses. Env reaches the build
// only as --secret, by the name of buildx's own variable that holds the value
// (secretEnv); never build args, --allow or --network.
func buildxArgs(builder, tag, dockerfile, ctxDir string, secretVars map[string]string, extra ...string) []string {
	args := []string{"buildx", "build", "--builder", builder, "--provenance=false", "--load", "-t", tag, "-f", dockerfile}
	for _, k := range slices.Sorted(maps.Keys(secretVars)) {
		args = append(args, "--secret", "id="+k+",env="+secretVars[k])
	}
	args = append(args, extra...)
	return append(args, ctxDir)
}

// maxEnvVar is Linux's limit for one NAME=value and its NUL (MAX_ARG_STRLEN).
const maxEnvVar = 128 << 10

// secretEnv puts env into variables for the buildx process: vars are its
// NAME=value entries, ids which NAME holds each key. In memory only, never a
// file: not even a tmpfs one, which could be swapped out or outlive a kill.
// The names are hanrel's own, so a key such as PATH or DOCKER_HOST cannot
// change what buildx itself does.
func secretEnv(env map[string]string) (ids map[string]string, vars []string, err error) {
	ids = make(map[string]string, len(env))
	for i, k := range slices.Sorted(maps.Keys(env)) {
		if err := validate.EnvKey(k); err != nil {
			return nil, nil, err
		}
		name := "HANREL_SECRET_" + strconv.Itoa(i)
		if strings.ContainsRune(env[k], 0) {
			return nil, nil, fmt.Errorf("env var %s holds a NUL byte, which no process can be given", k)
		}
		if len(name)+len(env[k])+2 > maxEnvVar {
			return nil, nil, fmt.Errorf("env var %s is too large (Linux allows 128 KiB for one); the app's own container could not start with it either", k)
		}
		ids[k] = name
		vars = append(vars, name+"="+env[k])
	}
	return ids, vars, nil
}

// ErrBuildx is wrapped by every failure of the build itself: Reason finds in
// the build's output what it was.
var ErrBuildx = errors.New("docker buildx build")

// buildx runs docker with args and env (childEnv, plus BUILDX_CONFIG for a
// team builder). On ctx cancel buildx gets SIGINT, which makes
// it cancel the BuildKit solve itself instead of relying on the daemon to
// notice a killed client; WaitDelay still bounds the wait and then kills it.
func buildx(ctx context.Context, log io.Writer, env, args []string) error {
	once := func() (raced bool, err error) {
		last := &lastLines{w: log}
		err = buildxOnce(ctx, last, env, args)
		return err != nil && ctx.Err() == nil && unpackFailed.MatchString(last.line()), err
	}
	raced, err := once()
	if !raced {
		return err
	}
	// Only the default builder (the planner image, and tests) fails for this.
	// Every step is cached by now: only the export runs again.
	slog.Warn("unpack race: a layer was removed while an image was unpacked, trying again", "for", "build")
	_, _ = io.WriteString(log, "hanrel: Docker removed a layer the image needs while unpacking it; exporting it again\n")
	if raced, err = once(); raced {
		return fmt.Errorf("%w (%w)", runtime.ErrUnpackRace, err)
	}
	return err
}

// unpackFailed is all of the line buildx ends with after an unpack race (see
// runtime.IsUnpackRace). Nothing less will do: that line quotes the command of
// a step that failed, which is the repo's.
var unpackFailed = regexp.MustCompile(`^ERROR: (failed to build: )?failed to solve: failed to prepare extraction snapshot "extract-[^" ]+ sha256:[0-9a-f]{64}": (NotFound: )?parent snapshot sha256:[0-9a-f]{64} does not exist: not found$`)

// lastLines passes writes on to w and keeps the last few KB.
type lastLines struct {
	w    io.Writer
	tail []byte
	cut  bool // something before tail was dropped
}

func (l *lastLines) Write(p []byte) (int, error) {
	l.tail = append(l.tail, p...)
	if n := len(l.tail) - 4<<10; n > 0 {
		l.tail, l.cut = append(l.tail[:0], l.tail[n:]...), true
	}
	return l.w.Write(p)
}

// line is the last line written, "" if its start is no longer kept.
func (l *lastLines) line() string {
	s := strings.TrimRight(string(l.tail), "\r\n")
	i := strings.LastIndexByte(s, '\n')
	if i < 0 && l.cut {
		return ""
	}
	return s[i+1:]
}

func buildxOnce(ctx context.Context, log io.Writer, env, args []string) error {
	//nolint:gosec // G204: fixed binary, no shell; args come from buildxArgs with a checked tag, hanrel's own paths and validated env keys.
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = env, log, log, waitDelay
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	err := cmd.Run()
	if errors.Is(err, syscall.E2BIG) {
		return errors.New("docker buildx build: the env vars are too large together (Linux allows about 2 MiB); the app's own container could not start with them either")
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBuildx, err)
	}
	return nil
}

// firstVerb returns the index of the git subcommand, skipping "-c k=v" pairs.
func firstVerb(args []string) int {
	i := 0
	for i+1 < len(args) && args[i] == "-c" {
		i += 2
	}
	return i
}

// config is the git -c options every call that talks to the server gets.
// Redirects are refused so a pinned https fetch (and its auth header) cannot
// be bounced to an unvalidated host. credential.helper is emptied so no
// helper is asked for or stores a credential.
func (f source) config() []string {
	file := "never"
	if f.local {
		file = "always"
	}
	return append([]string{"-c", "protocol.ext.allow=never", "-c", "protocol.ssh.allow=never", "-c", "protocol.file.allow=" + file, "-c", "http.followRedirects=false", "-c", "credential.helper="}, f.pin...)
}

// fetchArgs builds the git fetch argv; extra are options of hanrel's own.
func fetchArgs(repoURL, ref string, pin []string, local bool, extra ...string) []string {
	args := append(source{pin: pin, local: local}.config(), "fetch", "--depth", "1", "--no-tags")
	args = append(args, extra...)
	return append(args, "--", repoURL, ref)
}

// gitAuthEnv is the env that gives git an Authorization header for token,
// sent only to repoURL's scheme://host[:port]. Env, not -c: argv is visible to
// every local user in ps, and env never reaches .git/config.
func gitAuthEnv(repoURL, token string) []string {
	u, err := url.Parse(repoURL)
	if err != nil {
		return nil // the caller validated repoURL; without a header the fetch just fails
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	return []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http." + u.Scheme + "://" + u.Host + "/.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic " + basic}
}

// loopbackHTTPS reports whether raw is https to a literal loopback IP (the
// fake GitHub in tests). Only consulted when AllowLocal is set.
func loopbackHTTPS(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	a, err := netip.ParseAddr(u.Hostname())
	return err == nil && a.IsLoopback()
}

// pinArgs re-resolves an https host, requires every address to be public, and
// pins the first one with curl's RESOLVE so git cannot re-resolve to another IP.
func pinArgs(ctx context.Context, raw string, resolve validate.Resolver) ([]string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return nil, fmt.Errorf("%w: git url: only https can be pinned", validate.ErrInvalid)
	}
	host := u.Hostname()
	if _, err := netip.ParseAddr(host); err == nil {
		return nil, nil // literal IP, already checked by GitURL; nothing to re-resolve
	}
	addrs, err := resolve(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil, fmt.Errorf("%w: git url: host does not resolve", validate.ErrInvalid)
	}
	for _, a := range addrs {
		if err := validate.PublicAddr(a); err != nil {
			return nil, err
		}
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	ip := addrs[0].Unmap()
	ipStr := ip.String()
	if ip.Is6() {
		ipStr = "[" + ipStr + "]"
	}
	return []string{"-c", "http.curloptResolve=" + net.JoinHostPort(host, port) + ":" + ipStr}, nil
}

// childEnv is the whole environment a build subprocess sees: PATH, the docker
// client variables if set (XDG_RUNTIME_DIR locates the rootless socket), and
// for git the variables that keep it away from the hanrel user's config and
// from ever prompting (GIT_ASKPASS, SSH_ASKPASS and GIT_CONFIG_* are never
// inherited: an editor's askpass would make git hang). hanrel's own environment may hold secrets, so nothing
// else is inherited. DOCKER_CONTEXT is always "default", which is DOCKER_HOST or
// the default socket: the runtime's API client ignores contexts, and build and
// run must reach the same daemon. Left out, the CLI would use the active context
// of ~/.docker, and buildx refuses the builder "default" while that is another
// one, as with Docker Desktop.
func childEnv(git bool, home string) []string {
	env := []string{}
	for _, k := range []string{"PATH", "DOCKER_HOST", "DOCKER_CONFIG", "XDG_RUNTIME_DIR"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	if git {
		env = append(env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "HOME="+home)
	} else {
		env = append(env, "DOCKER_CONTEXT=default")
	}
	return env
}
