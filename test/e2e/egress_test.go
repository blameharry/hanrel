//go:build rootless

// Egress proof (CI job rootless, or scripts/rootless-local.sh): runtime
// containers and BuildKit RUN steps under rootless Docker as user hanrel
// reach the public internet and DNS, and nothing else: cloud metadata, Azure
// WireServer, the host's private address, host loopback via the slirp4netns
// gateway and the slirp4netns DNS address on a non DNS port are all rejected
// fast by the Layer 1 table (install/egress/egress.nft), whose counters
// prove it was the rule and not a timeout. With Layer 1 gone, the Layer 2
// host floor (install/egress/host-egress.nft) still holds for metadata and
// the host's own address, and a docker restart brings Layer 1 back.
//
// The setup script (.github/scripts/rootless-setup.sh) exports
// EGRESS_PRIVATE_IP (the host's private address, with an HTTP server on
// :18080, and one on 127.0.0.1:18081) and checks from the host, as root,
// that those targets are really reachable.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/runtime"
)

// probeImage is alpine (busybox nc, wget with TLS, nslookup), pinned by its
// multi-arch index digest.
const probeImage = "alpine:3.23.8@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2"

// probeScript takes targets as arguments (tcp:<host>:<port>, dns:<name>, or
// an https URL) and prints "OPEN <target> <seconds>" or "BLOCKED <target>
// <seconds>" for each, then DONE. It always exits 0.
const probeScript = `up() { cut -d' ' -f1 /proc/uptime; }
for t in "$@"; do
	s=$(up)
	case "$t" in
	tcp:*) a=${t#tcp:}; nc -z -w 3 "${a%:*}" "${a##*:}" >/dev/null 2>&1 ;;
	dns:*) nslookup "${t#dns:}" >/dev/null 2>&1 ;;
	*) wget -q -T 3 -O /dev/null "$t" >/dev/null 2>&1 ;;
	esac
	r=$?
	e=$(awk -v a="$s" -v b="$(up)" 'BEGIN { printf "%.2f", b - a }')
	if [ "$r" = 0 ]; then echo "OPEN $t $e"; else echo "BLOCKED $t $e"; fi
done
echo DONE
`

const egressNet = "hanrel-egresstest"

type target struct {
	arg  string
	open bool
}

func privateIP(t *testing.T) string {
	t.Helper()
	ip := os.Getenv("EGRESS_PRIVATE_IP")
	if ip == "" {
		t.Fatal("EGRESS_PRIVATE_IP is not set: run under the rootless setup script (CI job rootless or scripts/rootless-local.sh)")
	}
	if os.Getenv("EGRESS_METADATA") != "1" {
		t.Log("no metadata endpoint on this host (positive control skipped by the setup script); 169.254.169.254 must still be rejected fast")
	}
	return ip
}

func egressTargets(t *testing.T) []target {
	ip := privateIP(t)
	return []target{
		{"tcp:169.254.169.254:80", false}, // cloud metadata
		{"tcp:168.63.129.16:80", false},   // Azure WireServer
		{"tcp:" + ip + ":18080", false},   // the host's private address
		{"tcp:10.0.2.2:18081", false},     // host loopback via the slirp4netns gateway
		{"tcp:10.0.2.3:80", false},        // slirp4netns DNS address, not port 53
		{"https://github.com/", true},
		{"dns:github.com", true},
	}
}

func targetArgs(ts []target) []string {
	args := make([]string, len(ts))
	for i, tg := range ts {
		args[i] = tg.arg
	}
	return args
}

// checkProbe asserts every target has the expected verdict, and that every
// BLOCKED came back within 2s: a reject, not a drop timing out.
func checkProbe(t *testing.T, out string, ts []target) {
	t.Helper()
	got := map[string][2]string{}
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) == 3 && (f[0] == "OPEN" || f[0] == "BLOCKED") {
			got[f[1]] = [2]string{f[0], f[2]}
		}
	}
	for _, tg := range ts {
		v, ok := got[tg.arg]
		switch {
		case !ok:
			t.Errorf("%s: no probe result in %q", tg.arg, out)
		case tg.open && v[0] != "OPEN":
			t.Errorf("%s: %s after %ss, want OPEN", tg.arg, v[0], v[1])
		case !tg.open && v[0] != "BLOCKED":
			t.Errorf("%s: OPEN, want BLOCKED", tg.arg)
		case !tg.open:
			if s, err := strconv.ParseFloat(v[1], 64); err != nil || s >= 2 {
				t.Errorf("%s: BLOCKED after %ss, want a reject within 2s", tg.arg, v[1])
			}
		}
	}
	t.Logf("probe:\n%s", out)
}

//nolint:gosec // G204: fixed binary, no shell; args are test literals and docker IDs
func run(t *testing.T, name string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func mustRun(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := run(t, name, args...)
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return out
}

// nft runs nft as uid hanrel inside the rootless user and network
// namespaces: the netns file when rootlesskit detaches it, else the
// rootlesskit child's own (Docker 28's dockerd-rootless.sh does not detach).
func nft(t *testing.T, args ...string) (string, error) {
	t.Helper()
	state := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "dockerd-rootless")
	pid, err := os.ReadFile(filepath.Join(state, "child_pid")) //nolint:gosec // G304: rootlesskit's state file
	if err != nil {
		t.Fatal(err)
	}
	proc := "/proc/" + strings.TrimSpace(string(pid))
	ns := filepath.Join(state, "netns")
	if _, err := os.Stat(ns); err != nil { //nolint:gosec // G703: rootlesskit state dir under XDG_RUNTIME_DIR
		ns = proc + "/ns/net"
	}
	return run(t, "nsenter", append([]string{"--user=" + proc + "/ns/user", "--net=" + ns, "--preserve-credentials", "nft"}, args...)...)
}

// rejectCounters returns the packet counters of the egress_fwd reject rules
// that match @never4 and @private4.
func rejectCounters(t *testing.T) map[string]uint64 {
	t.Helper()
	out, err := nft(t, "-j", "list", "table", "inet", "hanrel_egress")
	if err != nil {
		t.Fatalf("nft list: %v\n%s", err, out)
	}
	var doc struct {
		Nftables []struct {
			Rule *struct {
				Chain string `json:"chain"`
				Expr  []struct {
					Match *struct {
						Right json.RawMessage `json:"right"`
					} `json:"match"`
					Counter *struct {
						Packets uint64 `json:"packets"`
					} `json:"counter"`
					Reject json.RawMessage `json:"reject"`
				} `json:"expr"`
			} `json:"rule"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("nft json: %v\n%s", err, out)
	}
	got := map[string]uint64{}
	for _, n := range doc.Nftables {
		if n.Rule == nil || n.Rule.Chain != "egress_fwd" {
			continue
		}
		var set string
		var packets uint64
		var counter, reject bool
		for _, e := range n.Rule.Expr {
			if e.Match != nil {
				switch string(e.Match.Right) {
				case `"@never4"`:
					set = "never4"
				case `"@private4"`:
					set = "private4"
				}
			}
			if e.Counter != nil {
				counter, packets = true, e.Counter.Packets
			}
			if e.Reject != nil {
				reject = true
			}
		}
		if set != "" && counter && reject {
			got[set] = packets
		}
	}
	if len(got) != 2 {
		t.Fatalf("reject rules for never4 and private4 not found: %v\n%s", got, out)
	}
	return got
}

func newRuntime(t *testing.T) *runtime.Runtime {
	t.Helper()
	rt, err := runtime.New(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !rt.Rootless() {
		t.Fatal("not rootless docker")
	}
	mustRun(t, "docker", "pull", "-q", probeImage)
	return rt
}

// runtimeProbe runs the probe through runtime.Run (CapDrop ALL, the real
// hardened path) on a project bridge and returns its output.
func runtimeProbe(t *testing.T, rt *runtime.Runtime, ts []target) string {
	t.Helper()
	ctx := context.Background()
	if err := rt.EnsureNetwork(ctx, egressNet); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = run(t, "docker", "network", "rm", egressNet) })
	// sleep keeps it from being restarted (unless-stopped) while logs are read.
	cmd := append([]string{"sh", "-c", probeScript + "exec sleep 600\n", "probe"}, targetArgs(ts)...)
	c, err := rt.Run(ctx, runtime.RunSpec{Image: probeImage, Network: egressNet, Cmd: cmd, Labels: map[string]string{"hanrel.test": "egress"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Stop(ctx, c.ID) }()
	var out bytes.Buffer
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		out.Reset()
		if err := rt.Logs(ctx, c.ID, false, &out); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), "DONE") {
			return out.String()
		}
	}
	t.Fatalf("probe did not finish: %q", out.String())
	return ""
}

func TestEgressRuntime(t *testing.T) {
	ts := egressTargets(t)
	checkProbe(t, runtimeProbe(t, newRuntime(t), ts), ts)
}

func TestEgressCountersMove(t *testing.T) {
	ts := egressTargets(t)
	rt := newRuntime(t)
	before := rejectCounters(t)
	runtimeProbe(t, rt, ts)
	after := rejectCounters(t)
	for _, set := range []string{"never4", "private4"} {
		if after[set] <= before[set] {
			t.Errorf("@%s reject counter %d -> %d, want an increase", set, before[set], after[set])
		}
	}
	t.Logf("reject counters before %v, after %v", before, after)
}

//nolint:gosec // G204: fixed git binary, no shell, args are test literals
func egressRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", "."},
		{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "egress"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func TestEgressBuild(t *testing.T) {
	ts := egressTargets(t)
	newRuntime(t)
	dir := egressRepo(t, map[string]string{
		"Dockerfile": "FROM " + probeImage + "\nCOPY probe.sh targets nonce /probe/\nRUN sh /probe/probe.sh $(cat /probe/targets) >/egress.txt; cat /egress.txt\n",
		"probe.sh":   probeScript,
		"targets":    strings.Join(targetArgs(ts), "\n") + "\n",
		"nonce":      strconv.FormatInt(time.Now().UnixNano(), 10), // never a cached RUN
	})
	const img = "hanrel/egresstest:build"
	var log bytes.Buffer
	b := build.Builder{AllowLocal: true}
	if _, err := b.Build(context.Background(), build.Request{RepoURL: dir, Ref: "main", ImageTag: img, CacheKey: "egresstest", Log: &log}); err != nil {
		t.Fatalf("build: %v\n%s", err, log.String())
	}
	t.Cleanup(func() { _, _ = run(t, "docker", "rmi", "-f", img) })
	checkProbe(t, mustRun(t, "docker", "run", "--rm", "--network", "none", img, "cat", "/egress.txt"), ts)
}

func TestEgressBuildNetworkHostRefused(t *testing.T) {
	newRuntime(t)
	dir := egressRepo(t, map[string]string{"Dockerfile": "FROM " + probeImage + "\nRUN --network=host true\n"})
	var log bytes.Buffer
	b := build.Builder{AllowLocal: true}
	_, err := b.Build(context.Background(), build.Request{RepoURL: dir, Ref: "main", ImageTag: "hanrel/egresstest:host", CacheKey: "egresstest", Log: &log})
	if err == nil {
		_, _ = run(t, "docker", "rmi", "-f", "hanrel/egresstest:host")
		t.Fatalf("RUN --network=host built:\n%s", log.String())
	}
	if !strings.Contains(log.String(), "network.host") {
		t.Fatalf("build failed without naming the network.host entitlement: %v\n%s", err, log.String())
	}
	// hanrel never passes --allow; prove the daemon refuses it on its own
	// (daemon.json builder.entitlements.network-host false).
	out, err := run(t, "docker", "buildx", "build", "--builder", "default", "--provenance=false", "--allow", "network.host", "--no-cache", "-t", "hanrel/egresstest:host", dir)
	if err == nil {
		_, _ = run(t, "docker", "rmi", "-f", "hanrel/egresstest:host")
		t.Fatalf("the daemon granted network.host to --allow:\n%s", out)
	}
	if !strings.Contains(out, "network.host") {
		t.Fatalf("--allow network.host failed without naming the entitlement: %v\n%s", err, out)
	}
	t.Logf("daemon refusal: %s", lastLine(out))
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return s[strings.LastIndexByte(s, '\n')+1:]
}

func TestEgressIPv6RulesPresent(t *testing.T) {
	out, err := nft(t, "list", "table", "inet", "hanrel_egress")
	if err != nil {
		t.Fatalf("nft list: %v\n%s", err, out)
	}
	for line := range strings.Lines(out) {
		if strings.Contains(line, "ip6 daddr != 2000::/3 counter") && strings.Contains(line, "reject with icmpx admin-prohibited") {
			return
		}
	}
	t.Fatalf("no ip6 daddr != 2000::/3 reject rule:\n%s", out)
}

// waitDocker waits until the daemon answers again after a restart.
func waitDocker(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
		if _, err := run(t, "docker", "info"); err == nil {
			return
		}
	}
	t.Fatal("docker did not come back")
}

// TestEgressHostFloor runs last: it deletes Layer 1 and restarts docker.
func TestEgressHostFloor(t *testing.T) {
	ip := privateIP(t)
	rt := newRuntime(t)
	if out, err := nft(t, "delete", "table", "inet", "hanrel_egress"); err != nil {
		t.Fatalf("delete table: %v\n%s", err, out)
	}
	restarted := false
	restart := func() {
		restarted = true
		mustRun(t, "systemctl", "--user", "restart", "docker")
		waitDocker(t)
	}
	t.Cleanup(func() {
		if !restarted { // never leave the box without Layer 1
			restart()
		}
	})
	if out, err := nft(t, "list", "table", "inet", "hanrel_egress"); err == nil {
		t.Fatalf("table still there after delete:\n%s", out)
	}
	ts := []target{
		{"tcp:169.254.169.254:80", false},
		{"tcp:" + ip + ":18080", false},
	}
	checkProbe(t, runtimeProbe(t, rt, ts), ts)

	// The wrapper reloads Layer 1 on every daemon start.
	restart()
	out, err := nft(t, "list", "table", "inet", "hanrel_egress")
	if err != nil || !strings.Contains(out, `comment "hanrel-egress v1"`) {
		t.Fatalf("Layer 1 not back after restart: %v\n%s", err, out)
	}
	t.Log("Layer 1 reloaded by the wrapper after systemctl --user restart docker")
}
