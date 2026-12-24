//go:build rootless

// Egress proof (CI job rootless, or scripts/rootless-local.sh): runtime
// containers, BuildKit RUN steps and dockerd's own fetches (ADD <url>) under
// rootless Docker as user hanrel reach the public internet and DNS, and
// nothing else. Cloud metadata, Azure WireServer, the host's private
// address, a private address that is not the host's (TCP and UDP), host
// loopback via the slirp4netns gateway, the slirp4netns DNS address on a non
// DNS port and a listener on the bridge gateway are all rejected fast by the
// Layer 1 table (install/egress/egress.nft); its counters prove it was the
// rule and not a timeout, and the live table must equal the committed
// listing (testdata/egress-table.txt). With Layer 1 gone, the Layer 2 host
// floor (install/egress/host-egress.nft) still holds for metadata and the
// host's own address, and a docker restart brings Layer 1 back.
//
// The setup script (.github/scripts/rootless-setup.sh) starts the fixtures,
// checks from the host as root that they are reachable, and exports
// EGRESS_PRIVATE_IP (the host's private address: HTTP on :18080, and HTTP
// on 127.0.0.1:18081) and EGRESS_NONHOST_IP (a netns behind a veth: HTTP on
// :18080, UDP echo on :18082).
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

// probeScript takes targets as arguments (tcp:<host>:<port>,
// udp:<host>:<port> answered with "pong", dns:<name>, or an https URL) and
// prints "OPEN <target> <seconds>" or "BLOCKED <target> <seconds>" for
// each, then DONE. It always exits 0. URLs are only ever public controls
// that must be OPEN, so they get 15 s: the slirp4netns path in a nested box
// can take over 3 s, and a refusal never waits on this timeout.
const probeScript = `up() { cut -d' ' -f1 /proc/uptime; }
for t in "$@"; do
	s=$(up)
	case "$t" in
	tcp:*) a=${t#tcp:}; nc -z -w 3 "${a%:*}" "${a##*:}" >/dev/null 2>&1 ;;
	udp:*) a=${t#udp:}; [ "$(echo ping | nc -u -w 3 "${a%:*}" "${a##*:}" 2>/dev/null)" = pong ] ;;
	dns:*) nslookup "${t#dns:}" >/dev/null 2>&1 ;;
	*) wget -q -T 15 -O /dev/null "$t" >/dev/null 2>&1 ;;
	esac
	r=$?
	e=$(awk -v a="$s" -v b="$(up)" 'BEGIN { printf "%.2f", b - a }')
	if [ "$r" = 0 ]; then echo "OPEN $t $e"; else echo "BLOCKED $t $e"; fi
done
echo DONE
`

const (
	egressNet    = "hanrel-egresstest"
	gatewayPort  = "18083"
	loPort       = "18084"
	listenerWait = 30 * time.Second
)

type target struct {
	arg  string
	open bool
}

func env(t *testing.T, k string) string {
	t.Helper()
	v := os.Getenv(k)
	if v == "" {
		t.Fatalf("%s is not set: run under the rootless setup script (CI job rootless or scripts/rootless-local.sh)", k)
	}
	return v
}

// egressTargets is every destination a container or build step must not
// reach, plus the public controls (nc, wget and DNS) it must reach.
// gateway is the bridge gateway, where netnsListener listens.
func egressTargets(t *testing.T, gateway string) []target {
	ip, nonhost := env(t, "EGRESS_PRIVATE_IP"), env(t, "EGRESS_NONHOST_IP")
	if os.Getenv("EGRESS_METADATA") != "1" {
		t.Log("no metadata endpoint on this host (the setup script skips that control outside GitHub Actions); 169.254.169.254 must still be rejected fast")
	}
	return []target{
		{"tcp:169.254.169.254:80", false},    // cloud metadata
		{"tcp:168.63.129.16:80", false},      // Azure WireServer
		{"tcp:" + ip + ":18080", false},      // the host's private address
		{"tcp:" + nonhost + ":18080", false}, // a private address that is not the host's
		{"udp:" + nonhost + ":18082", false},
		{"tcp:10.0.2.2:18081", false},                 // host loopback via the slirp4netns gateway
		{"tcp:10.0.2.3:80", false},                    // slirp4netns DNS address, not port 53
		{"tcp:" + gateway + ":" + gatewayPort, false}, // a listener in the rootless netns
		{"tcp:github.com:443", true},                  // nc itself works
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

//nolint:gosec // G204: fixed binaries, no shell; args are test literals, fixture addresses and docker IDs
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

func run(t *testing.T, name string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	out, err := command(ctx, name, args...).CombinedOutput()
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

// nsenterArgs enters the rootless user and network namespaces as uid
// hanrel: the netns file when rootlesskit detaches it, else the rootlesskit
// child's own (Docker 28's dockerd-rootless.sh does not detach).
func nsenterArgs(t *testing.T) []string {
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
	return []string{"--user=" + proc + "/ns/user", "--net=" + ns, "--preserve-credentials"}
}

func nft(t *testing.T, args ...string) (string, error) {
	t.Helper()
	return run(t, "nsenter", append(append(nsenterArgs(t), "nft"), args...)...)
}

func mustNft(t *testing.T, args ...string) string {
	t.Helper()
	out, err := nft(t, args...)
	if err != nil {
		t.Fatalf("nft %v: %v\n%s", args, err, out)
	}
	return out
}

// denyCounters sums the packet counters of the rules that jump to deny, by
// chain and the set they match ("egress_fwd/never4", "egress_in/", ...).
func denyCounters(t *testing.T) map[string]uint64 {
	t.Helper()
	out := mustNft(t, "-j", "list", "table", "inet", "hanrel_egress")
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
					Jump *struct {
						Target string `json:"target"`
					} `json:"jump"`
				} `json:"expr"`
			} `json:"rule"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("nft json: %v\n%s", err, out)
	}
	got := map[string]uint64{}
	for _, n := range doc.Nftables {
		if n.Rule == nil {
			continue
		}
		set, packets, deny := "", uint64(0), false
		for _, e := range n.Rule.Expr {
			if e.Match != nil {
				var s string
				if json.Unmarshal(e.Match.Right, &s) == nil && strings.HasPrefix(s, "@") && s != "@optin" {
					set = s[1:]
				}
			}
			if e.Counter != nil {
				packets = e.Counter.Packets
			}
			if e.Jump != nil && e.Jump.Target == "deny" {
				deny = true
			}
		}
		if deny {
			got[n.Rule.Chain+"/"+set] += packets
		}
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

// gateway returns the gateway address of a docker network.
func gateway(t *testing.T, network string) string {
	t.Helper()
	gw := strings.TrimSpace(mustRun(t, "docker", "network", "inspect", "-f", "{{range .IPAM.Config}}{{.Gateway}}{{end}}", network))
	if gw == "" {
		t.Fatalf("network %s has no gateway", network)
	}
	return gw
}

// netnsListener starts an HTTP server as hanrel inside the rootless netns
// on bind:port and waits until ss shows it listening there: the positive
// control for the probes that expect it refused. (Connecting from inside
// the netns is no control: egress_out refuses that too.) Bound to 0.0.0.0
// it listens on every bridge gateway.
func netnsListener(t *testing.T, bind, port string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	args := append(nsenterArgs(t), "python3", "-m", "http.server", "--bind", bind, "--directory", t.TempDir(), port)
	cmd := command(ctx, "nsenter", args...)
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = cmd.Wait() })
	var out string
	for deadline := time.Now().Add(listenerWait); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		out, _ = run(t, "nsenter", append(nsenterArgs(t), "ss", "-Hltn", "sport = :"+port)...)
		if strings.Contains(out, bind+":"+port) {
			return
		}
	}
	t.Fatalf("listener %s:%s not up inside the netns: %q", bind, port, out)
}

// runtimeProbe runs the probe through runtime.Run (CapDrop ALL, the real
// hardened path) on the test project bridge and returns its output.
func runtimeProbe(t *testing.T, rt *runtime.Runtime, ts []target) string {
	t.Helper()
	return probeOn(t, rt, egressNet, ts)
}

// probeOn runs the probe like runtimeProbe, on network.
func probeOn(t *testing.T, rt *runtime.Runtime, network string, ts []target) string {
	t.Helper()
	ctx := context.Background()
	// sleep keeps it from being restarted (unless-stopped) while logs are read.
	cmd := append([]string{"sh", "-c", probeScript + "exec sleep 600\n", "probe"}, targetArgs(ts)...)
	c, err := rt.Run(ctx, runtime.RunSpec{Image: probeImage, Network: network, Cmd: cmd, Labels: map[string]string{"hanrel.test": "egress"}})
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

// projectNet creates the test project bridge and returns its gateway and
// its interface name (br- plus the first 12 hex of the network ID).
func projectNet(t *testing.T, rt *runtime.Runtime) (gw, iface string) {
	t.Helper()
	if err := rt.EnsureNetwork(context.Background(), egressNet); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = run(t, "docker", "network", "rm", egressNet) })
	id := strings.TrimSpace(mustRun(t, "docker", "network", "inspect", "-f", "{{.Id}}", egressNet))
	return gateway(t, egressNet), "br-" + id[:12]
}

// optin adds iface to @optin for the rest of the test.
func optin(t *testing.T, iface string) {
	t.Helper()
	mustNft(t, "add", "element", "inet", "hanrel_egress", "optin", "{ "+iface+" }")
	t.Cleanup(func() { _, _ = nft(t, "delete", "element", "inet", "hanrel_egress", "optin", "{ "+iface+" }") })
}

var (
	counterRe = regexp.MustCompile(`counter packets \d+ bytes \d+`)
	// optinElemsRe is the elements line of @optin: runtime state that
	// hanrel serve fills (project opt-ins), not part of the policy.
	optinElemsRe = regexp.MustCompile(`(\tset optin \{\n\t\ttype ifname\n)\t\telements = \{[^}]*\}\n`)
)

// TestEgressTableStructure: the live table, counters and @optin members
// aside, is exactly the committed listing, so dropping a rule or a set
// element fails here even where no probe covers it. Regenerate the listing
// only with a deliberate change to install/egress/egress.nft.
func TestEgressTableStructure(t *testing.T) {
	got := counterRe.ReplaceAllString(mustNft(t, "list", "table", "inet", "hanrel_egress"), "counter")
	got = optinElemsRe.ReplaceAllString(got, "$1")
	want, err := os.ReadFile(filepath.Join("testdata", "egress-table.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("live table differs from testdata/egress-table.txt:\n%s", got)
	}
}

func TestEgressRuntime(t *testing.T) {
	rt := newRuntime(t)
	gw, _ := projectNet(t, rt)
	netnsListener(t, "0.0.0.0", gatewayPort)
	ts := egressTargets(t, gw)
	checkProbe(t, runtimeProbe(t, rt, ts), ts)
}

func TestEgressCountersMove(t *testing.T) {
	rt := newRuntime(t)
	gw, _ := projectNet(t, rt)
	netnsListener(t, "0.0.0.0", gatewayPort)
	ts := egressTargets(t, gw)
	before := denyCounters(t)
	runtimeProbe(t, rt, ts)
	after := denyCounters(t)
	for _, k := range []string{"egress_fwd/never4", "egress_fwd/private4", "egress_in/"} {
		if after[k] <= before[k] {
			t.Errorf("%s deny counter %d -> %d, want an increase", k, before[k], after[k])
		}
	}
	t.Logf("deny counters before %v, after %v", before, after)
}

// TestEgressOptinRuntime: a project bridge in @optin reaches private ranges
// (TCP and UDP) but still not metadata, and not the host itself (Layer 2).
func TestEgressOptinRuntime(t *testing.T) {
	rt := newRuntime(t)
	_, iface := projectNet(t, rt)
	optin(t, iface)
	nonhost := env(t, "EGRESS_NONHOST_IP")
	ts := []target{
		{"tcp:" + nonhost + ":18080", true},
		{"udp:" + nonhost + ":18082", true},
		{"tcp:169.254.169.254:80", false},
		{"tcp:" + env(t, "EGRESS_PRIVATE_IP") + ":18080", false},
	}
	checkProbe(t, runtimeProbe(t, rt, ts), ts)
}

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
		cmd := command(context.Background(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

// build runs the real hanrel build path on a repo made of files.
func buildRepo(t *testing.T, tag string, files map[string]string) (string, error) {
	t.Helper()
	var log bytes.Buffer
	b := build.Builder{AllowLocal: true}
	img := "hanrel/egresstest:" + tag
	_, err := b.Build(context.Background(), build.Request{RepoURL: egressRepo(t, files), Ref: "main", ImageTag: img, CacheKey: "egresstest", Log: &log})
	if err == nil {
		t.Cleanup(func() { _, _ = run(t, "docker", "rmi", "-f", img) })
	}
	return log.String(), err
}

// buildProbe runs the probe in a RUN step and returns what it printed.
func buildProbe(t *testing.T, tag string, ts []target) string {
	t.Helper()
	log, err := buildRepo(t, tag, map[string]string{
		"Dockerfile": "FROM " + probeImage + "\nCOPY probe.sh targets nonce /probe/\nRUN sh /probe/probe.sh $(cat /probe/targets) >/egress.txt; cat /egress.txt\n",
		"probe.sh":   probeScript,
		"targets":    strings.Join(targetArgs(ts), "\n") + "\n",
		"nonce":      strconv.FormatInt(time.Now().UnixNano(), 10), // never a cached RUN
	})
	if err != nil {
		t.Fatalf("build: %v\n%s", err, log)
	}
	return mustRun(t, "docker", "run", "--rm", "--network", "none", "hanrel/egresstest:"+tag, "cat", "/egress.txt")
}

func TestEgressBuild(t *testing.T) {
	newRuntime(t)
	gw := gateway(t, "bridge") // RUN steps use the default bridge
	netnsListener(t, "0.0.0.0", gatewayPort)
	ts := egressTargets(t, gw)
	checkProbe(t, buildProbe(t, "build", ts), ts)
}

// TestEgressBuildOptinIgnored: even with docker0 in @optin, build steps get
// no private ranges.
func TestEgressBuildOptinIgnored(t *testing.T) {
	newRuntime(t)
	optin(t, "docker0")
	nonhost := env(t, "EGRESS_NONHOST_IP")
	ts := []target{
		{"tcp:" + nonhost + ":18080", false},
		{"udp:" + nonhost + ":18082", false},
		{"https://github.com/", true},
	}
	checkProbe(t, buildProbe(t, "optin", ts), ts)
}

// TestEgressBuildADD: dockerd fetches ADD <url> itself, from its own
// namespace (egress_out): public URLs work, private and metadata ones fail.
func TestEgressBuildADD(t *testing.T) {
	newRuntime(t)
	if log, err := buildRepo(t, "addpublic", map[string]string{"Dockerfile": "FROM " + probeImage + "\nADD https://github.com/robots.txt /robots.txt\n"}); err != nil {
		t.Fatalf("ADD of a public URL failed: %v\n%s", err, log)
	}
	before := denyCounters(t)
	for _, u := range []string{
		"http://" + env(t, "EGRESS_NONHOST_IP") + ":18080/index.html",
		"http://169.254.169.254/latest/meta-data/",
	} {
		start := time.Now()
		log, err := buildRepo(t, "addprivate", map[string]string{"Dockerfile": "FROM " + probeImage + "\nADD " + u + " /x\n"})
		if err == nil {
			t.Errorf("ADD %s built", u)
			continue
		}
		// The table's reset, not an HTTP error from an endpoint it reached:
		// AWS IMDSv2 answers this request 401, Azure IMDS 400.
		if !strings.Contains(log, "connection refused") {
			t.Errorf("ADD %s failed, but not with connection refused: %v\n%s", u, err, log)
			continue
		}
		t.Logf("ADD %s refused after %s: %s", u, time.Since(start).Round(time.Millisecond), lastLine(log))
	}
	after := denyCounters(t)
	for _, k := range []string{"egress_out/never4", "egress_out/private4"} {
		if after[k] <= before[k] {
			t.Errorf("%s deny counter %d -> %d, want an increase", k, before[k], after[k])
		}
	}
}

// TestEgressBuildADDLocal: dockerd's own fetches cannot reach inside the
// rootless netns: another project's container IP (on a published and a
// non-published port), a bridge gateway listener and a loopback listener
// are refused. A published port through 127.0.0.1 stays reachable, by
// design: it is the same app the proxy serves at its public URL.
func TestEgressBuildADDLocal(t *testing.T) {
	rt := newRuntime(t)
	gw, _ := projectNet(t, rt)
	netnsListener(t, "0.0.0.0", gatewayPort)
	netnsListener(t, "127.0.0.1", loPort)
	// Another project's app: HTTP on 8080 (published) and 8081 (not).
	serve := `serve() { while true; do printf 'HTTP/1.0 200 OK\r\nContent-Length: 3\r\n\r\nok\n' | nc -l -p "$1" >/dev/null; done; }; serve 8081 & serve 8080`
	ctx := context.Background()
	c, err := rt.Run(ctx, runtime.RunSpec{Image: probeImage, Network: egressNet, Cmd: []string{"sh", "-c", serve}, Port: 8080, Labels: map[string]string{"hanrel.test": "egress"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Stop(ctx, c.ID) })
	if err := rt.WaitHealthy(ctx, c.Addr, "", runtime.Visitor{}, time.Minute); err != nil {
		t.Fatalf("published port %s: %v", c.Addr, err)
	}
	cip := strings.TrimSpace(mustRun(t, "docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", c.ID))
	// Positive control: both ports answer from a container on its bridge.
	ctl := []target{{"tcp:" + cip + ":8080", true}, {"tcp:" + cip + ":8081", true}}
	checkProbe(t, runtimeProbe(t, rt, ctl), ctl)

	add := func(tag, u string) (string, error) {
		return buildRepo(t, tag, map[string]string{"Dockerfile": "FROM " + probeImage + "\nADD " + u + " /x\n"})
	}
	_, port, _ := strings.Cut(c.Addr, ":")
	if log, err := add("addpublished", "http://127.0.0.1:"+port+"/published"); err != nil {
		t.Fatalf("ADD of a published port failed: %v\n%s", err, log)
	}
	for _, u := range []string{
		"http://" + cip + ":8081/",
		"http://" + cip + ":8080/",
		"http://" + gw + ":" + gatewayPort + "/",
		"http://127.0.0.1:" + loPort + "/",
	} {
		start := time.Now()
		log, err := add("addlocal", u)
		if err == nil {
			t.Errorf("ADD %s built", u)
			continue
		}
		if s := time.Since(start); s > 10*time.Second {
			t.Errorf("ADD %s refused only after %s", u, s)
		}
		t.Logf("ADD %s refused: %s", u, lastLine(log))
	}
}

func TestEgressBuildNetworkHostRefused(t *testing.T) {
	newRuntime(t)
	files := map[string]string{"Dockerfile": "FROM " + probeImage + "\nRUN --network=host true\n"}
	log, err := buildRepo(t, "host", files)
	if err == nil {
		t.Fatalf("RUN --network=host built:\n%s", log)
	}
	if !strings.Contains(log, "network.host") {
		t.Fatalf("build failed without naming the network.host entitlement: %v\n%s", err, log)
	}
	// hanrel never passes --allow; prove the daemon refuses it on its own
	// (daemon.json builder.entitlements.network-host false).
	out, err := run(t, "docker", "buildx", "build", "--builder", "default", "--provenance=false", "--allow", "network.host", "--no-cache", "-t", "hanrel/egresstest:host", egressRepo(t, files))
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
	out := mustNft(t, "list", "table", "inet", "hanrel_egress")
	for line := range strings.Lines(out) {
		if strings.Contains(line, `iifname { "br-*", "docker0" } ip6 daddr != 2000::/3 counter`) && strings.Contains(line, "jump deny") {
			return
		}
	}
	t.Fatalf("no ip6 daddr != 2000::/3 deny rule:\n%s", out)
}

// restartDocker restarts the rootless daemon and waits until it answers
// and the wrapper has loaded Layer 1 again.
func restartDocker(t *testing.T) {
	t.Helper()
	mustRun(t, "systemctl", "--user", "restart", "docker")
	var out string
	var err error
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
		if _, err = run(t, "docker", "info"); err != nil {
			continue
		}
		if out, err = nft(t, "list", "table", "inet", "hanrel_egress"); err == nil && strings.Contains(out, `comment "hanrel-egress v1"`) {
			return
		}
	}
	t.Fatalf("docker or Layer 1 not back after restart: %v\n%s", err, out)
}

// TestEgressHostFloor deletes Layer 1, probes, and restarts docker, which
// reloads it; the cleanup restarts docker on any early exit too, so the
// tests that follow, in any order, see a fresh daemon with Layer 1.
func TestEgressHostFloor(t *testing.T) {
	ip := env(t, "EGRESS_PRIVATE_IP")
	rt := newRuntime(t)
	projectNet(t, rt)
	mustNft(t, "delete", "table", "inet", "hanrel_egress")
	restarted := false
	t.Cleanup(func() {
		if !restarted {
			restartDocker(t)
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
	restarted = true
	restartDocker(t)
	t.Log("Layer 1 reloaded by the wrapper after systemctl --user restart docker")
}
