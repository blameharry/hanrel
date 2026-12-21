// Package build fetches a validated git ref into a throwaway directory and
// builds its Dockerfile with docker buildx.
package build

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/validate"
)

// ErrNoDockerfile means the repo root has no regular file named Dockerfile.
var ErrNoDockerfile = errors.New("no Dockerfile at repo root (framework detection arrives in phase 2)")

// imageTagRe is hanrel/<project>:<deployID>: a project name (the same DNS
// label as validate.ProjectName) and a docker tag.
var imageTagRe = regexp.MustCompile(`^hanrel/[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

// waitDelay bounds how long Wait waits for output pipes after the process
// exits or is killed, so a grandchild holding them cannot block a build.
const waitDelay = 5 * time.Second

// Request names what to build. ImageTag is set by the caller (hanrel/<project>:<deployID>).
type Request struct {
	RepoURL, Ref, ImageTag string
	Log                    io.Writer
}

// Result is the built image tag and the commit it was built from.
type Result struct{ Image, Commit string }

// Builder builds images. AllowLocal is only set by tests; there is no CLI flag.
type Builder struct {
	Resolve    validate.Resolver
	AllowLocal bool
}

// Build validates r, fetches r.Ref at depth 1 into a fresh temp dir, and runs
// docker buildx build --load. The temp dir is removed on every path.
func (b *Builder) Build(ctx context.Context, r Request) (Result, error) {
	if !imageTagRe.MatchString(r.ImageTag) {
		return Result{}, fmt.Errorf("%w: image tag: must be hanrel/<project>:<tag>", validate.ErrInvalid)
	}
	if err := validate.Ref(r.Ref); err != nil {
		return Result{}, err
	}
	local := b.AllowLocal && filepath.IsAbs(r.RepoURL)
	var pin []string
	if !local && !strings.HasPrefix(r.RepoURL, "https://") {
		// ponytail: ssh (ssh:// and git@host:path) is refused in phase 1. OpenSSH
		// reads the hanrel user's ~/.ssh keys and config from the passwd home, so it
		// would offer them to any host a tenant names. Phase 3 adds ssh with isolated
		// per-project deploy keys, -F /dev/null, IdentitiesOnly and its own known_hosts.
		return Result{}, fmt.Errorf("%w: git url: only https repository URLs are supported; ssh is not supported until deploy keys arrive (phase 3)", validate.ErrInvalid)
	}
	if !local {
		if err := validate.GitURL(ctx, r.RepoURL, b.Resolve); err != nil {
			return Result{}, err
		}
		var err error
		if pin, err = pinArgs(ctx, r.RepoURL, b.Resolve); err != nil {
			return Result{}, err
		}
	}
	log := r.Log
	if log == nil {
		log = io.Discard
	}

	tmp, err := os.MkdirTemp("", "hanrel-build-")
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	// HOME is an empty sibling of the checkout, never the checkout itself:
	// a repo shipping its own .gitconfig must not become git's global config.
	home, src := filepath.Join(tmp, "home"), filepath.Join(tmp, "src")
	for _, d := range []string{home, src} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return Result{}, err
		}
	}
	gitEnv := childEnv(true, home)
	git := func(stdout io.Writer, args ...string) error {
		//nolint:gosec // G204: fixed binary, no shell; args are literals plus a URL and ref that passed validate.GitURL/Ref (or an absolute path only when AllowLocal, which only tests set).
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = src, gitEnv, stdout, log, waitDelay
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("git %s: %w", args[firstVerb(args)], err)
		}
		return nil
	}
	var head bytes.Buffer
	for _, step := range []struct {
		out  io.Writer
		args []string
	}{
		{log, []string{"init", "-q"}},
		{log, fetchArgs(r.RepoURL, r.Ref, pin, local)},
		{log, []string{"checkout", "-q", "FETCH_HEAD"}},
		{&head, []string{"rev-parse", "HEAD"}},
	} {
		if err := git(step.out, step.args...); err != nil {
			return Result{}, err
		}
	}

	if fi, err := os.Lstat(filepath.Join(src, "Dockerfile")); err != nil || !fi.Mode().IsRegular() {
		return Result{}, ErrNoDockerfile
	}
	// Phase 1 never passes build args or secrets.
	//nolint:gosec // G204: fixed binary, no shell; the only variable arg is ImageTag, checked against imageTagRe above.
	cmd := exec.CommandContext(ctx, "docker", "buildx", "build", "--load", "-t", r.ImageTag, ".")
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = src, childEnv(false, ""), log, log, waitDelay
	if err := cmd.Run(); err != nil {
		return Result{}, fmt.Errorf("docker buildx build: %w", err)
	}
	return Result{Image: r.ImageTag, Commit: strings.TrimSpace(head.String())}, nil
}

// firstVerb returns the index of the git subcommand, skipping "-c k=v" pairs.
func firstVerb(args []string) int {
	i := 0
	for i+1 < len(args) && args[i] == "-c" {
		i += 2
	}
	return i
}

// fetchArgs builds the git fetch argv. Redirects are refused so a pinned
// https fetch cannot be bounced to an unvalidated host.
func fetchArgs(repoURL, ref string, pin []string, local bool) []string {
	file := "never"
	if local {
		file = "always"
	}
	args := []string{"-c", "protocol.ext.allow=never", "-c", "protocol.ssh.allow=never", "-c", "protocol.file.allow=" + file, "-c", "http.followRedirects=false"}
	args = append(args, pin...)
	return append(args, "fetch", "--depth", "1", "--no-tags", "--", repoURL, ref)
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
// from ever prompting. hanrel's own environment may hold secrets, so nothing
// else is inherited. DOCKER_CONTEXT is left out on purpose: the runtime's API
// client ignores contexts, and build and run must reach the same daemon.
func childEnv(git bool, home string) []string {
	env := []string{}
	for _, k := range []string{"PATH", "DOCKER_HOST", "DOCKER_CONFIG", "XDG_RUNTIME_DIR"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	if git {
		env = append(env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "HOME="+home)
	}
	return env
}
