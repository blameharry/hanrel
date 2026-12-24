//go:build rootless

package build

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

const (
	gateBuilder   = "hanrel-bk-gate"
	gateBuilder2  = "hanrel-bk-gate2"
	gateListener  = "hanrel-bk-gate-listen"
	gateNet       = "hanrel-bk-gate-net"
	gateNextImage = "hanrel-gate/bk-next"
)

// TestBuilderGate is the Phase 3 feasibility gate for the per-team rootless
// BuildKit container (CI job rootless, or scripts/rootless-local.sh): the
// approved flag set starts rootlesskit plus buildkitd as a hanrel subuid,
// builds through the buildx remote driver with a warm cache, and keeps
// BuildKit's own step sandbox, the entitlement refusals, the frontend
// allowlist, the egress policy and icc off.
func TestBuilderGate(t *testing.T) {
	ctx := t.Context()
	if out, err := dockerCmd(ctx, "info", "--format", "{{json .SecurityOptions}}"); err != nil || !strings.Contains(out, "name=rootless") {
		t.Fatalf("not rootless docker: %v\n%s", err, out)
	}
	privateIP := os.Getenv("EGRESS_PRIVATE_IP")
	if privateIP == "" {
		t.Fatal("EGRESS_PRIVATE_IP is not set: run under the rootless setup script (CI job rootless or scripts/rootless-local.sh)")
	}
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	subStart, subCount := ownSubuids(t)
	files := gateFiles(t, subCount)
	// A private buildx config dir: builder entries never touch hanrel's own.
	bx := &gateCLI{config: t.TempDir()}
	cleanup := func() {
		bg := context.Background()
		for _, b := range []string{gateBuilder, gateBuilder2} {
			_, _ = bx.run(bg, "buildx", "rm", "--force", b)
		}
		for _, c := range []string{gateBuilder, gateBuilder2, gateListener} {
			_, _ = cli.ContainerRemove(bg, c, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
		for _, v := range []string{gateBuilder + "-state", gateBuilder2 + "-state"} {
			_, _ = cli.VolumeRemove(bg, v, client.VolumeRemoveOptions{Force: true})
		}
		_, _ = cli.NetworkRemove(bg, gateNet, client.NetworkRemoveOptions{})
		_, _ = dockerCmd(bg, "rmi", "-f", gateNextImage+":1", gateNextImage+":2", gateNextImage+":3")
	}
	cleanup() // leftovers from an interrupted run
	t.Cleanup(cleanup)

	if out, err := dockerCmd(ctx, "pull", "-q", buildkitImage); err != nil {
		t.Fatalf("pull %s: %v\n%s", buildkitImage, err, out)
	}
	caps := []string{"SETUID", "SETGID"}
	ok := t.Run("starts", func(t *testing.T) {
		cold, logs, err := startBuilder(ctx, cli, bx, gateBuilder, files, caps)
		if err != nil && strings.Contains(logs, "newuidmap") {
			t.Logf("newuidmap failed with %v, retrying with DAC_OVERRIDE: %v\n%s", caps, err, logs)
			caps = append(caps, "DAC_OVERRIDE")
			cold, logs, err = startBuilder(ctx, cli, bx, gateBuilder, files, caps)
		}
		if err != nil {
			t.Fatalf("builder did not start with caps %v: %v\n%s", caps, err, logs)
		}
		t.Logf("builder up with CapAdd %v, cold start %s (container start to bootstrap)", caps, cold.Round(time.Millisecond))
	})
	if !ok {
		t.Fatal("builder did not start; skipping the rest")
	}

	plan := filepath.Join(t.TempDir(), "plan.json")
	raw, err := os.ReadFile("testdata/railpack-plan-node.json")
	if err == nil {
		raw, err = pinPlanImages(raw)
	}
	if err == nil {
		err = os.WriteFile(plan, raw, 0o644) //nolint:gosec // test fixture, read by the docker CLI only
	}
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "next")
	if err := os.CopyFS(src, os.DirFS("testdata/gate/next")); err != nil {
		t.Fatal(err)
	}
	edit := func(t *testing.T, n int) {
		t.Helper()
		page := filepath.Join(src, "app", "page.js")
		if err := os.WriteFile(page, fmt.Appendf(nil, "export default function Page() {\n  return <h1>hanrel builder gate %d %d</h1>;\n}\n", n, time.Now().UnixNano()), 0o644); err != nil { //nolint:gosec // fixture
			t.Fatal(err)
		}
	}
	railpack := func(ctx context.Context, out ...string) (string, error) {
		args := append([]string{"buildx", "build", "--builder", gateBuilder, "--provenance=false", "--progress", "plain",
			"--build-arg", "BUILDKIT_SYNTAX=" + railpackFrontend, "--build-arg", "cache-key=gate", "-f", plan}, out...)
		return bx.run(ctx, append(args, src)...)
	}

	var warm time.Duration
	t.Run("cached-build", func(t *testing.T) {
		start := time.Now()
		if out, err := railpack(ctx, "--load", "-t", gateNextImage+":1"); err != nil {
			t.Fatalf("cold build: %v\n%s", err, out)
		}
		cold := time.Since(start)
		edit(t, 1)
		start = time.Now()
		out, err := railpack(ctx, "--load", "-t", gateNextImage+":2")
		if err != nil {
			t.Fatalf("warm build: %v\n%s", err, out)
		}
		warm = time.Since(start)
		t.Logf("cold build %s, warm build (source change, --load) %s", cold.Round(time.Millisecond), warm.Round(time.Millisecond))
		if !stepCached(t, out, "npm install") {
			t.Errorf("install step not CACHED:\n%s", out)
		}
		if stepCached(t, out, "npm run build") {
			t.Errorf("build step CACHED, the source change was not seen:\n%s", out)
		}
		serves(t, gateNextImage+":2")
	})

	t.Run("load-cost", func(t *testing.T) {
		edit(t, 2)
		start := time.Now()
		if out, err := railpack(ctx, "--output", "type=cacheonly"); err != nil {
			t.Fatalf("warm cacheonly build: %v\n%s", err, out)
		}
		cacheonly := time.Since(start)
		edit(t, 3)
		start = time.Now()
		out, err := railpack(ctx, "--load", "-t", gateNextImage+":3")
		if err != nil {
			t.Fatalf("warm --load build: %v\n%s", err, out)
		}
		load := time.Since(start)
		t.Logf("load=%s (warm --load %s, warm cacheonly %s)", (load - cacheonly).Round(time.Millisecond), load.Round(time.Millisecond), cacheonly.Round(time.Millisecond))
	})

	var stepLog string
	t.Run("seccomp-in-steps", func(t *testing.T) {
		secret := filepath.Join(t.TempDir(), "k")
		if err := os.WriteFile(secret, []byte("gate-secret-value"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := bx.run(ctx, "buildx", "build", "--builder", gateBuilder, "--provenance=false", "--progress", "plain", "--no-cache",
			"--output", "type=cacheonly", "--secret", "id=K,src="+secret, "--build-arg", "NONCE="+nonce(), "testdata/gate/bk-secret")
		if err != nil {
			t.Fatalf("build: %v\n%s", err, out)
		}
		stepLog = out
		if !regexp.MustCompile(`(?m) Seccomp:\t2$`).MatchString(out) {
			t.Errorf("step does not run under a seccomp filter (want Seccomp:\\t2):\n%s", out)
		}
		if !strings.Contains(out, "secret-len 17") || strings.Contains(out, "gate-secret-value") {
			t.Errorf("secret mount: want its length and never its value in the log:\n%s", out)
		}
	})

	t.Run("no-insecure", func(t *testing.T) {
		for _, c := range []struct{ run, ent string }{
			{"RUN --security=insecure true", "security.insecure"},
			{"RUN --network=host true", "network.host"},
		} {
			// The labs syntax (docker/dockerfile, on the allowlist) parses
			// --security; with and without --allow, so the refusal is the
			// daemon's own, not only the client's.
			df := "# syntax=docker/dockerfile:1-labs\nFROM " + alpineImage + "\n" + c.run + "\n"
			for _, allow := range [][]string{nil, {"--allow", c.ent}} {
				args := append([]string{"buildx", "build", "--builder", gateBuilder, "--provenance=false", "--progress", "plain", "--no-cache", "--output", "type=cacheonly"}, allow...)
				out, err := bx.run(ctx, append(args, dockerfileDir(t, df))...)
				if err == nil {
					t.Errorf("%q built (args %v):\n%s", c.run, allow, out)
					continue
				}
				if !strings.Contains(out, c.ent) {
					t.Errorf("%q failed without naming %s: %v\n%s", c.run, c.ent, err, out)
					continue
				}
				t.Logf("%q %v refused: %s", c.run, allow, lastLine(out))
			}
		}
	})

	t.Run("frontend-allowlist", func(t *testing.T) {
		df := "# syntax=docker.io/tonistiigi/dockerfile:labs\nFROM " + alpineImage + "\n"
		out, err := bx.run(ctx, "buildx", "build", "--builder", gateBuilder, "--provenance=false", "--progress", "plain", "--output", "type=cacheonly", dockerfileDir(t, df))
		if err == nil {
			t.Errorf("frontend outside the allowlist built:\n%s", out)
		} else {
			t.Logf("tonistiigi/dockerfile refused: %s", lastLine(out))
		}
		if out, err := railpack(ctx, "--output", "type=cacheonly"); err != nil {
			t.Errorf("Railpack frontend by digest: %v\n%s", err, out)
		}
	})

	t.Run("egress-run", func(t *testing.T) {
		ts := []probeTarget{
			{"tcp:169.254.169.254:80", false, true},
			{"tcp:" + privateIP + ":18080", false, true},
			{"tcp:10.0.2.2:18081", false, true},
			{"https://github.com/", true, false},
		}
		checkGateProbe(t, buildProbe(ctx, t, bx, ts), ts)
	})

	t.Run("egress-fetch", func(t *testing.T) {
		for _, df := range []string{
			"FROM " + alpineImage + "\nADD http://169.254.169.254/ /x\n",
			"FROM " + alpineImage + "\nADD http://" + privateIP + ":18080/ /x\n",
			"FROM " + privateIP + ":18080/x\n",
		} {
			out, err := bx.run(ctx, "buildx", "build", "--builder", gateBuilder, "--provenance=false", "--progress", "plain", "--no-cache", "--output", "type=cacheonly", dockerfileDir(t, df))
			first := lastLine(df)
			if err == nil {
				t.Errorf("%q built:\n%s", first, out)
				continue
			}
			// The egress table answers TCP with a reset: a refusal, not
			// a timeout, and never an HTTP answer.
			if !strings.Contains(out, "connection refused") {
				t.Errorf("%q failed, but not with connection refused: %v\n%s", first, err, out)
				continue
			}
			t.Logf("%q refused: %s", first, lastLine(out))
		}
	})

	t.Run("icc-off", func(t *testing.T) {
		if _, logs, err := startBuilder(ctx, cli, bx, gateBuilder2, files, caps); err != nil {
			t.Fatalf("second builder: %v\n%s", err, logs)
		}
		listen := "while true; do nc -l -p 9999 >/dev/null 2>&1; done"
		lctx, stop := context.WithCancel(ctx)
		defer stop()
		df := "FROM " + alpineImage + "\nARG NONCE\nRUN timeout 300 sh -c '" + listen + "' || true\n"
		dir := dockerfileDir(t, df)
		go func() {
			_, _ = bx.run(lctx, "buildx", "build", "--builder", gateBuilder2, "--provenance=false", "--no-cache", "--output", "type=cacheonly", "--build-arg", "NONCE="+nonce(), dir)
		}()
		ip2 := bridgeIP(ctx, t, cli, gateBuilder2, "bridge")
		// Positive control: the step's listener answers on the builder's
		// docker0 address (steps share the builder's network namespace).
		listening(ctx, t, gateBuilder2, ip2)

		if _, err := cli.NetworkCreate(ctx, gateNet, client.NetworkCreateOptions{Driver: "bridge", Labels: map[string]string{"hanrel": "1"}}); err != nil {
			t.Fatal(err)
		}
		if out, err := dockerCmd(ctx, "run", "-d", "--name", gateListener, "--label", "hanrel=1", "--network", gateNet, "--cap-drop", "ALL",
			"--security-opt", "no-new-privileges:true", alpineImage, "sh", "-c", listen); err != nil {
			t.Fatalf("listener container: %v\n%s", err, out)
		}
		ip3 := bridgeIP(ctx, t, cli, gateListener, gateNet)
		listening(ctx, t, gateListener, ip3)

		ts := []probeTarget{
			{"tcp:" + ip2 + ":9999", false, false}, // the other builder, same docker0
			{"tcp:" + ip3 + ":9999", false, false}, // a project bridge: private range
			{"https://github.com/", true, false},
		}
		checkGateProbe(t, buildProbe(ctx, t, bx, ts), ts)
	})

	t.Run("uid-mapped", func(t *testing.T) {
		res, err := cli.ContainerInspect(ctx, gateBuilder, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		own := os.Getuid()
		procs := descendants(t, res.Container.State.Pid)
		if len(procs) < 2 {
			t.Fatalf("builder init %d has %d processes, want rootlesskit and buildkitd", res.Container.State.Pid, len(procs))
		}
		for pid, uids := range procs {
			for _, u := range uids {
				if u == own || u < subStart || u >= subStart+subCount {
					t.Errorf("pid %d runs with uids %v, want all inside hanrel's subuids [%d, %d)", pid, uids, subStart, subStart+subCount)
					break
				}
			}
		}
		t.Logf("%d builder processes, all hanrel subuids: %v", len(procs), procs)

		if stepLog == "" {
			t.Fatal("no step log (seccomp-in-steps failed)")
		}
		m := regexp.MustCompile(`(?s) uid_map\n(.*?)\n#\d+ \S+ end_uid_map`).FindStringSubmatch(stepLog)
		if m == nil {
			t.Fatalf("no uid_map in step log:\n%s", stepLog)
		}
		lines := 0
		for line := range strings.Lines(m[1]) {
			f := strings.Fields(line)
			if len(f) != 5 { // "#N <time> <inside> <outside> <count>"
				t.Fatalf("uid_map line %q", line)
			}
			outside, err1 := strconv.Atoi(f[3])
			n, err2 := strconv.Atoi(f[4])
			if err1 != nil || err2 != nil {
				t.Fatalf("uid_map line %q", line)
			}
			// Container uid 0 is hanrel itself; a step must map only to
			// container uids 1 and up, inside the container's range.
			if outside < 1 || outside+n-1 > subCount {
				t.Errorf("step uid_map %q leaves the builder's range [1, %d]", strings.Join(f[2:], " "), subCount)
			}
			lines++
		}
		if lines == 0 {
			t.Errorf("empty step uid_map:\n%s", stepLog)
		}
		t.Logf("step uid_map:\n%s", m[1])
	})
	if warm > 0 {
		t.Logf("summary: CapAdd %v, warm build %s", caps, warm.Round(time.Millisecond))
	}
}

type gateFileSet struct{ toml, subuid string }

// gateFiles writes buildkitd.toml and the subuid/subgid file the builder
// binds read only. The dir and files are world readable: the container's
// uid 1000 is a hanrel subuid on the host.
func gateFiles(t *testing.T, subCount int) gateFileSet {
	t.Helper()
	dir, err := os.MkdirTemp("", "hanrel-bk-gate-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // the builder's subuid reads these
		t.Fatal(err)
	}
	quoted := make([]string, len(frontendAllow))
	for i, r := range frontendAllow {
		quoted[i] = strconv.Quote(r)
	}
	toml := "insecure-entitlements = []\n\n[worker.oci]\n  gc = true\n  maxUsedSpace = \"5GB\"\n\n" +
		"[frontend.\"gateway.v0\"]\n  allowedRepositories = [" + strings.Join(quoted, ", ") + "]\n"
	// rootlesskit maps step uid 0 to the container's uid 1000 and then
	// steps 1.. to these ranges in order: every container uid except 0
	// (hanrel itself) and 1000. Container uids 1..999 are needed too: with
	// only 1001.. a default 65536 subuid range leaves steps short of 65534
	// (nobody, nogroup), and apt's sandbox fails with setgroups EINVAL.
	ids := fmt.Sprintf("user:1:999\nuser:1001:%d\n", subCount-1000)
	fs := gateFileSet{toml: filepath.Join(dir, "buildkitd.toml"), subuid: filepath.Join(dir, "subuid")}
	for p, s := range map[string]string{fs.toml: toml, fs.subuid: ids} {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil { //nolint:gosec // see above
			t.Fatal(err)
		}
	}
	return fs
}

// ownSubuids returns the test user's /etc/subuid range.
func ownSubuids(t *testing.T) (start, count int) {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open("/etc/subuid")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p := strings.Split(strings.TrimSpace(sc.Text()), ":")
		if len(p) == 3 && (p[0] == u.Username || p[0] == u.Uid) {
			start, err1 := strconv.Atoi(p[1])
			count, err2 := strconv.Atoi(p[2])
			if err1 != nil || err2 != nil || count < 65536 {
				t.Fatalf("/etc/subuid line %q: want at least 65536 subuids (steps need uid 65534)", sc.Text())
			}
			return start, count
		}
	}
	t.Fatalf("no /etc/subuid entry for %s", u.Username)
	return 0, 0
}

// startBuilder creates and starts one team builder container with the
// approved flag set, registers it with buildx and waits for buildkitd. It
// returns the cold start (container start to bootstrap) and, on failure,
// the container's logs.
func startBuilder(ctx context.Context, cli *client.Client, bx *gateCLI, name string, fs gateFileSet, caps []string) (time.Duration, string, error) {
	bg := context.Background()
	_, _ = bx.run(bg, "buildx", "rm", "--force", name)
	_, _ = cli.ContainerRemove(bg, name, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	_, _ = cli.VolumeRemove(bg, name+"-state", client.VolumeRemoveOptions{Force: true})

	// The state volume is made and handed to uid 1000 by a one shot
	// container (chown only), and the builder mounts it with NoCopy:
	// Docker's copy-up of the image's dir fails rootless on the runner
	// (set xattr system.posix_acl_default: invalid argument).
	if out, err := dockerCmd(ctx, "run", "--rm", "--network", "none", "--cap-drop", "ALL", "--cap-add", "CHOWN", "--security-opt", "no-new-privileges:true",
		"--label", "hanrel=1", "-v", name+"-state:/state", alpineImage, "chown", "1000:1000", "/state"); err != nil {
		return 0, out, fmt.Errorf("state volume: %w", err)
	}
	pids := int64(4096)
	tmpfs := "size=64m,mode=0700,uid=1000"
	cfg := &container.Config{
		Image:  buildkitImage,
		User:   "1000:1000",
		Labels: map[string]string{"hanrel": "1"},
		Cmd:    []string{"--addr", "unix:///run/user/1000/buildkit/buildkitd.sock", "--config", "/home/user/.config/buildkit/buildkitd.toml"},
	}
	hc := &container.HostConfig{
		NetworkMode:   "bridge",
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled},
		CapDrop:       []string{"ALL"},
		CapAdd:        caps,
		// The approved builder exception: rootlesskit needs a nested user
		// namespace and mounts (no Docker seccomp profile), buildkitd needs
		// an unmasked /proc for each step, and newuidmap is setuid (no
		// no-new-privileges). No apparmor=unconfined: it is not part of the
		// exception and is a no-op rootless. systempaths=unconfined is CLI only: the API form is empty (non
		// nil) MaskedPaths and ReadonlyPaths, exactly what the CLI sends.
		SecurityOpt:    []string{"seccomp=unconfined"},
		MaskedPaths:    []string{},
		ReadonlyPaths:  []string{},
		Privileged:     false,
		ReadonlyRootfs: true,
		// /tmp too: rootlesskit's child makes its bind0 dir under /tmp
		// whatever TMPDIR says, and the rootfs is read only.
		Tmpfs:     map[string]string{"/run/user/1000": tmpfs, "/home/user/.local/tmp": tmpfs, "/tmp": tmpfs},
		Resources: container.Resources{Memory: 2 << 30, MemorySwap: 2 << 30, NanoCPUs: 2e9, PidsLimit: &pids},
		Mounts: []mount.Mount{
			{Type: mount.TypeVolume, Source: name + "-state", Target: "/home/user/.local/share/buildkit", VolumeOptions: &mount.VolumeOptions{NoCopy: true}},
			{Type: mount.TypeBind, Source: fs.toml, Target: "/home/user/.config/buildkit/buildkitd.toml", ReadOnly: true},
			{Type: mount.TypeBind, Source: fs.subuid, Target: "/etc/subuid", ReadOnly: true},
			{Type: mount.TypeBind, Source: fs.subuid, Target: "/etc/subgid", ReadOnly: true},
		},
	}
	res, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Name: name, Config: cfg, HostConfig: hc})
	if err != nil {
		return 0, "", fmt.Errorf("create: %w", err)
	}
	logs := func() string { out, _ := dockerCmd(bg, "logs", res.ID); return out }
	start := time.Now()
	if _, err := cli.ContainerStart(ctx, res.ID, client.ContainerStartOptions{}); err != nil {
		return 0, logs(), fmt.Errorf("start: %w", err)
	}
	if out, err := bx.run(ctx, "buildx", "create", "--name", name, "--driver", "remote", "docker-container://"+name); err != nil {
		return 0, logs(), fmt.Errorf("buildx create: %w\n%s", err, out)
	}
	deadline := start.Add(30 * time.Second)
	for {
		bctx, cancel := context.WithDeadline(ctx, deadline)
		out, err := bx.run(bctx, "buildx", "inspect", "--bootstrap", name)
		cancel()
		if err == nil {
			return time.Since(start), "", nil
		}
		if time.Now().After(deadline) {
			return 0, logs(), fmt.Errorf("bootstrap within 30s: %w\n%s", err, out)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// buildx runs the docker CLI with a private config dir (buildx builders).
type gateCLI struct{ config string }

func (b *gateCLI) run(ctx context.Context, args ...string) (string, error) {
	//nolint:gosec // G204: fixed binary, no shell; args are test literals and temp paths.
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = append(childEnv(false, ""), "DOCKER_CONFIG="+b.config)
	cmd.WaitDelay = waitDelay
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

// dockerfileDir writes a build context holding only a Dockerfile.
func dockerfileDir(t *testing.T, df string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(df), 0o644); err != nil { //nolint:gosec // fixture
		t.Fatal(err)
	}
	return dir
}

func nonce() string { return strconv.FormatInt(time.Now().UnixNano(), 10) }

// stepCached reports whether the plain progress log shows step as CACHED.
func stepCached(t *testing.T, out, step string) bool {
	t.Helper()
	m := regexp.MustCompile(`(?m)^#(\d+) ` + regexp.QuoteMeta(step) + `$`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no %q step in log:\n%s", step, out)
	}
	return strings.Contains(out, "\n#"+m[1]+" CACHED\n")
}

type probeTarget struct {
	arg  string
	open bool
	fast bool // BLOCKED must come back within 2s (a reject, not a drop)
}

// buildProbe runs testdata/gate/bk-probe in a RUN step of the gate builder.
func buildProbe(ctx context.Context, t *testing.T, bx *gateCLI, ts []probeTarget) string {
	t.Helper()
	args := make([]string, len(ts))
	for i, tg := range ts {
		args[i] = tg.arg
	}
	out, err := bx.run(ctx, "buildx", "build", "--builder", gateBuilder, "--provenance=false", "--progress", "plain", "--no-cache",
		"--output", "type=cacheonly", "--build-arg", "TARGETS="+strings.Join(args, " "), "--build-arg", "NONCE="+nonce(), "testdata/gate/bk-probe")
	if err != nil {
		t.Fatalf("probe build: %v\n%s", err, out)
	}
	return out
}

// checkGateProbe reads the probe's lines out of a plain progress log
// ("#N <time> OPEN|BLOCKED <target> <seconds>").
func checkGateProbe(t *testing.T, out string, ts []probeTarget) {
	t.Helper()
	got := map[string][2]string{}
	for _, m := range regexp.MustCompile(`(?m)^#\d+ \S+ (OPEN|BLOCKED) (\S+) ([0-9.]+)$`).FindAllStringSubmatch(out, -1) {
		got[m[2]] = [2]string{m[1], m[3]}
	}
	for _, tg := range ts {
		v, ok := got[tg.arg]
		switch {
		case !ok:
			t.Errorf("%s: no probe result in:\n%s", tg.arg, out)
		case tg.open && v[0] != "OPEN":
			t.Errorf("%s: %s after %ss, want OPEN", tg.arg, v[0], v[1])
		case !tg.open && v[0] != "BLOCKED":
			t.Errorf("%s: OPEN, want BLOCKED", tg.arg)
		case !tg.open && tg.fast:
			if s, err := strconv.ParseFloat(v[1], 64); err != nil || s >= 2 {
				t.Errorf("%s: BLOCKED after %ss, want a reject within 2s", tg.arg, v[1])
			}
		}
		if ok {
			t.Logf("%s %s %ss", v[0], tg.arg, v[1])
		}
	}
}

// bridgeIP returns a container's IPv4 address on network.
func bridgeIP(ctx context.Context, t *testing.T, cli *client.Client, name, network string) string {
	t.Helper()
	res, err := cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ep := res.Container.NetworkSettings.Networks[network]
	if ep == nil || !ep.IPAddress.IsValid() {
		t.Fatalf("%s has no address on %s", name, network)
	}
	return ep.IPAddress.String()
}

// listening waits until a listener on ip:9999 answers from inside the
// container itself: the positive control for a BLOCKED probe.
func listening(ctx context.Context, t *testing.T, name, ip string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		out, err := dockerCmd(ctx, "exec", name, "nc", "-z", "-w", "2", ip, "9999")
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no listener on %s:9999 in %s: %v\n%s", ip, name, err, out)
		}
		time.Sleep(time.Second)
	}
}

// descendants returns pid and every process below it, with their real,
// effective, saved and filesystem uids as the host sees them.
func descendants(t *testing.T, root int) map[int][]int {
	t.Helper()
	ents, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	parent := map[int]int{}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat") //nolint:gosec // G304: procfs
		if err != nil {
			continue // exited
		}
		// "pid (comm) state ppid ...": comm may hold spaces and parens.
		f := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
		if len(f) > 1 {
			parent[pid], _ = strconv.Atoi(f[1])
		}
	}
	under := func(pid int) bool {
		for ; pid > 1; pid = parent[pid] {
			if pid == root {
				return true
			}
		}
		return false
	}
	got := map[int][]int{}
	for pid := range parent {
		if !under(pid) {
			continue
		}
		status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)) //nolint:gosec // G304: procfs
		if err != nil {
			continue
		}
		m := regexp.MustCompile(`(?m)^Uid:\s+(\d+)\s+(\d+)\s+(\d+)\s+(\d+)$`).FindSubmatch(status)
		if m == nil {
			t.Fatalf("/proc/%d/status has no Uid line", pid)
		}
		uids := make([]int, 4)
		for i := range uids {
			uids[i], _ = strconv.Atoi(string(m[i+1]))
		}
		got[pid] = uids
	}
	if _, ok := got[root]; !ok {
		t.Fatal(errors.New("builder init pid not found in /proc (is dockerd in another pid namespace?)"))
	}
	return got
}

// teamBuilders returns product Builders on the rootless daemon (config from
// the hanrel user's real /etc/subuid and /etc/subgid) and two team scopes,
// whose builders are removed at the end.
func teamBuilders(t *testing.T) (*Builders, [2]Scope) {
	t.Helper()
	n := nonce()[10:]
	scopes := [2]Scope{{ScopeTeam, "tma_" + n}, {ScopeTeam, "tmb_" + n}}
	return rootlessBuilders(t, scopes[:]...), scopes
}

// rootlessBuilders returns product Builders on the rootless daemon and
// removes the builders of scopes at the end.
func rootlessBuilders(t *testing.T, scopes ...Scope) *Builders {
	t.Helper()
	rt, err := runtime.New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !rt.Rootless() {
		t.Fatal("not rootless docker")
	}
	bk := &Builders{Runtime: rt, ConfDir: filepath.Join(t.TempDir(), "buildkit"), IdleStop: time.Hour}
	if err := bk.WriteConfig(true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, s := range scopes {
			name, _ := s.Name()
			if err := rt.RemoveBuilder(context.Background(), name); err != nil {
				t.Errorf("RemoveBuilder %s: %v", name, err)
			}
		}
	})
	return bk
}

// teamBuild builds dir (holding a Dockerfile) in s's builder with the
// product argv and returns the plain progress log.
func teamBuild(t *testing.T, bk *Builders, s Scope, dir, tag string, env map[string]string) string {
	t.Helper()
	var log bytes.Buffer
	name, release, err := bk.Acquire(t.Context(), s, &log)
	if err != nil {
		t.Fatalf("Acquire %+v: %v\n%s", s, err, log.String())
	}
	defer release()
	ids, values, err := secretEnv(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = dockerCmd(context.Background(), "rmi", "-f", tag) })
	args := buildxArgs(name, tag, filepath.Join(dir, "Dockerfile"), dir, ids, "--progress", "plain")
	if err := buildx(t.Context(), &log, append(bk.env(), values...), args); err != nil {
		t.Fatalf("build %s in %s: %v\n%s", tag, name, err, log.String())
	}
	return log.String()
}

func TestTeamBuildersDoNotShareCacheMounts(t *testing.T) {
	bk, teams := teamBuilders(t)
	teamBuild(t, bk, teams[0], dockerfileDir(t, "FROM "+alpineImage+"\nRUN --mount=type=cache,id=shared,target=/c sh -c 'echo A > /c/f'\n"), "hanrel/bkt-cache:a", nil)
	out := teamBuild(t, bk, teams[1], dockerfileDir(t, "FROM "+alpineImage+"\nRUN --mount=type=cache,id=shared,target=/c sh -c 'cat /c/f || echo empty'\n"), "hanrel/bkt-cache:b", nil)
	if !regexp.MustCompile(`(?m)^#\d+ \S+ empty$`).MatchString(out) || regexp.MustCompile(`(?m)^#\d+ \S+ A$`).MatchString(out) {
		t.Fatalf("team B saw team A's cache mount (want empty):\n%s", out)
	}
}

func TestTeamBuildersDoNotShareSecretLayers(t *testing.T) {
	bk, teams := teamBuilders(t)
	dir := dockerfileDir(t, "FROM "+alpineImage+"\nRUN --mount=type=secret,id=K,env=K sh -c 'echo $K > /k'\n")
	teamBuild(t, bk, teams[0], dir, "hanrel/bkt-secret:a", map[string]string{"K": "a"})
	out := teamBuild(t, bk, teams[1], dir, "hanrel/bkt-secret:b", map[string]string{"K": "b"})
	got, err := dockerCmd(t.Context(), "run", "--rm", "--network", "none", "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true", "hanrel/bkt-secret:b", "cat", "/k")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, got)
	}
	if strings.TrimSpace(got) != "b" {
		t.Fatalf("team B's image /k = %q, want b (a cross-team layer hit):\n%s", got, out)
	}
}

// TestPreviewBuilderNoProductionLayer: a project's previews build in their
// own builder, so a production layer built with a secret mount is never
// reused for a preview, and a preview's cache mount never reaches production.
func TestPreviewBuilderNoProductionLayer(t *testing.T) {
	n := nonce()[10:]
	team, preview := Scope{ScopeTeam, "tm_" + n}, Scope{ScopePreview, "p_" + n}
	bk := rootlessBuilders(t, team, preview)
	dir := dockerfileDir(t, "FROM "+alpineImage+"\nRUN --mount=type=secret,id=K,env=K sh -c 'echo $K > /k'\n")
	teamBuild(t, bk, team, dir, "hanrel/bkp-secret:prod", map[string]string{"K": "prod"})
	out := teamBuild(t, bk, preview, dir, "hanrel/bkp-secret:preview", map[string]string{"K": "preview"})
	got, err := dockerCmd(t.Context(), "run", "--rm", "--network", "none", "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true", "hanrel/bkp-secret:preview", "cat", "/k")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, got)
	}
	if strings.TrimSpace(got) != "preview" {
		t.Fatalf("preview image /k = %q, want preview (a production layer hit):\n%s", got, out)
	}

	teamBuild(t, bk, preview, dockerfileDir(t, "FROM "+alpineImage+"\nRUN --mount=type=cache,id=x,target=/c sh -c 'echo P > /c/f'\n"), "hanrel/bkp-cache:preview", nil)
	out = teamBuild(t, bk, team, dockerfileDir(t, "FROM "+alpineImage+"\nRUN --mount=type=cache,id=x,target=/c sh -c 'cat /c/f || echo empty'\n"), "hanrel/bkp-cache:prod", nil)
	if !regexp.MustCompile(`(?m)^#\d+ \S+ empty$`).MatchString(out) || regexp.MustCompile(`(?m)^#\d+ \S+ P$`).MatchString(out) {
		t.Fatalf("production saw the preview's cache mount (want empty):\n%s", out)
	}
}

// TestForkBuilderCold: every fork deploy builds in a fresh builder, so two
// fork builds of the same repo share no cache. The same pair of builds in
// one team builder does hit the cache, so the check is not vacuous.
func TestForkBuilderCold(t *testing.T) {
	n := nonce()[10:]
	forks := []Scope{{ScopeFork, "d_a" + n}, {ScopeFork, "d_b" + n}}
	team := Scope{ScopeTeam, "tm_" + n}
	bk := rootlessBuilders(t, append(forks, team)...)
	dir := dockerfileDir(t, "FROM "+alpineImage+"\nRUN echo fork > /f\n")
	cached := regexp.MustCompile(`(?m)^#\d+ CACHED$`)
	teamBuild(t, bk, forks[0], dir, "hanrel/bkf-cold:a", nil)
	if out := teamBuild(t, bk, forks[1], dir, "hanrel/bkf-cold:b", nil); cached.MatchString(out) {
		t.Fatalf("second fork build hit a cache:\n%s", out)
	}
	for _, s := range forks {
		name, _ := s.Name()
		if c, _, err := bk.Runtime.Inspect(t.Context(), name); err != nil || c.ID != "" {
			t.Errorf("fork builder %s left after release: %q, %v", name, c.ID, err)
		}
	}
	teamBuild(t, bk, team, dir, "hanrel/bkf-cold:c", nil)
	if out := teamBuild(t, bk, team, dir, "hanrel/bkf-cold:d", nil); !cached.MatchString(out) {
		t.Fatalf("control: the second team build hit no cache:\n%s", out)
	}
}

// A builder killed in the middle of a step (a power cut, out of memory) leaves
// none of the step's secrets in its state volume, and what a hanrel before the
// tmpfs left there goes when the builder is made again.
func TestKilledBuilderKeepsNoSecret(t *testing.T) {
	ctx := t.Context()
	s := Scope{ScopeTeam, "tmk_" + nonce()[10:]}
	bk := rootlessBuilders(t, s)
	name, err := s.Name()
	if err != nil {
		t.Fatal(err)
	}
	secret := "marker-" + nonce()
	const state = "/home/user/.local/share/buildkit"
	in := func(user, script string) string { // in a container of its own, so no tmpfs hides the volume
		t.Helper()
		out, err := dockerCmd(ctx, "run", "--rm", "--network", "none", "--user", user, "--entrypoint", "sh", "-v", name+"-state:"+state, buildkitImage, "-c", script)
		if err != nil {
			t.Fatalf("%s: %v\n%s", script, err, out)
		}
		return strings.TrimSpace(out)
	}
	// Regular files only: BusyBox's grep -r follows links, so it read all of
	// /bin/busybox once for each of its 300 names in the Alpine layer. That took
	// minutes, and the step, then 120 s long, was over before the kill.
	search := "find " + state + " -type f -exec grep -lF " + secret + " {} + 2>/dev/null || true"

	var log syncBuffer
	_, release, err := bk.Acquire(ctx, s, &log)
	if err != nil {
		t.Fatalf("Acquire: %v\n%s", err, log.String())
	}
	defer release()
	ids, values, err := secretEnv(map[string]string{"K": secret})
	if err != nil {
		t.Fatal(err)
	}
	dir := dockerfileDir(t, "FROM "+alpineImage+"\nRUN --mount=type=secret,id=K,env=K sh -c 'echo len ${#K}; while :; do sleep 1; done'\n")
	done := make(chan error, 1)
	go func() {
		done <- buildx(ctx, &log, append(bk.env(), values...), buildxArgs(name, "hanrel/bkt-kill:a", filepath.Join(dir, "Dockerfile"), dir, ids, "--progress", "plain"))
	}()
	running := regexp.MustCompile(fmt.Sprintf(`(?m)^#\d+ \S+ len %d$`, len(secret)))
	for end := time.Now().Add(2 * time.Minute); !running.MatchString(log.String()); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the step never ran:\n%s", log.String())
		}
	}
	// The builder does hold it now: else this test would find nothing for the
	// wrong reason, such as BuildKit writing it elsewhere.
	if out, err := dockerCmd(ctx, "exec", name, "sh", "-c", search); err != nil || !strings.Contains(out, "/executor/") {
		t.Fatalf("a running step's config is not where the tmpfs is: %v %q", err, out)
	}
	select {
	case err := <-done:
		t.Fatalf("the build ended before the kill, so this proves nothing: %v\n%s", err, log.String())
	default:
	}
	if out, err := dockerCmd(ctx, "kill", name); err != nil {
		t.Fatalf("kill: %v\n%s", err, out)
	}
	<-done
	if got := in("0:0", search); got != "" {
		t.Errorf("on the disk after the kill: %s", got)
	}

	// As an older hanrel left it: the file in the volume, and a container of
	// another spec, which is made again.
	old := state + "/runc-overlayfs/executor/old"
	in("1000:1000", "mkdir -p "+old+"/rootfs && echo "+secret+" > "+old+"/config.json")
	if got := in("0:0", search); got == "" {
		t.Fatal("the search finds nothing")
	}
	if out, err := dockerCmd(ctx, "rm", "-f", name); err != nil {
		t.Fatalf("rm: %v\n%s", err, out)
	}
	_, again, err := bk.Acquire(ctx, s, &log)
	if err != nil {
		t.Fatalf("Acquire again: %v\n%s", err, log.String())
	}
	defer again()
	if got := in("0:0", search); got != "" {
		t.Errorf("an older hanrel's leftovers: %s", got)
	}
}

// syncBuffer is a bytes.Buffer a build writes while a test reads it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}
