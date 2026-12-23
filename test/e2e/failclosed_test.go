//go:build rootless && integration

package e2e

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/egress"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

// settle polls a deploy until it leaves building and starting.
func (h harness) settle(t *testing.T, dep store.Deploy) store.Deploy {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Minute); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		h.call(t, "GET", "/api/deploys/"+dep.ID, nil, &dep)
		if dep.Status != "building" && dep.Status != "starting" {
			return dep
		}
	}
	t.Fatalf("deploy %s still %s", dep.ID, dep.Status)
	return dep
}

// containersOf lists the containers (running or not) of a deploy.
func containersOf(t *testing.T, deployID string) []string {
	t.Helper()
	return strings.Fields(mustRun(t, "docker", "ps", "-aq", "--filter", "label=hanrel=1", "--filter", "label=hanrel.deploy="+deployID))
}

// TestEgressFailClosed: with the Layer 1 table flushed, then gone, a deploy and a rollback
// over the API fail with an egress error and start nothing, while the live
// app keeps serving. A docker restart through systemd reloads the table,
// brings the live container back on its published port, and deploys work
// again.
func TestEgressFailClosed(t *testing.T) {
	dir := t.TempDir()
	h, out, stopServe := startServe(t, dir)
	t.Cleanup(func() { _ = stopServe() })
	lines := strings.Split(out.String(), "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[0], "Admin token") {
		t.Fatalf("serve printed no bootstrap token: %q", out.String())
	}
	h.token = lines[1]
	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": repo(t, "app"), "port": 3000}, &p)
	t.Cleanup(func() {
		_ = stopServe() // cleanup reads serve's store: stop it first
		cleanup(t, dir, p.ID)
	})
	h.setEnv(t, "VERSION", "1")
	d1 := h.deploy(t, "/api/projects/"+project+"/deploys", map[string]string{})
	expectVersion(t, h, "version=1")
	ids := containersOf(t, d1.ID)
	if len(ids) != 1 {
		t.Fatalf("d1 containers = %v", ids)
	}
	rt := newRuntime(t)
	c, running, err := rt.Inspect(context.Background(), ids[0])
	if err != nil || !running || c.Addr == "" {
		t.Fatalf("inspect d1: %+v %v %v", c, running, err)
	}

	restarted := true
	t.Cleanup(func() {
		if !restarted {
			restartDocker(t)
		}
	})
	refused := func(path string) {
		t.Helper()
		var dep store.Deploy
		if code := h.call(t, "POST", path, map[string]string{}, &dep); code != http.StatusAccepted {
			t.Fatalf("POST %s: %d", path, code)
		}
		dep = h.settle(t, dep)
		if dep.Status != "failed" || !strings.Contains(dep.Error, "egress policy is not loaded") {
			t.Fatalf("POST %s: deploy = %+v, want failed on egress", path, dep)
		}
		if got := containersOf(t, dep.ID); len(got) != 0 {
			t.Fatalf("POST %s: containers started: %v", path, got)
		}
		t.Logf("POST %s refused: %.300s", path, dep.Error)
	}
	deploys, rollback := "/api/projects/"+project+"/deploys", "/api/deploys/"+d1.ID+"/rollback"

	// A flush keeps the table, its comment, sets and chains (all policy
	// accept) but drops every rule.
	restarted = false
	mustNft(t, "flush", "table", "inet", "hanrel_egress")
	refused(deploys)
	refused(rollback)
	// Deleted outright.
	mustNft(t, "delete", "table", "inet", "hanrel_egress")
	refused(deploys)
	refused(rollback)
	expectVersion(t, h, "version=1")

	restartDocker(t)
	restarted = true
	// unless-stopped brings d1 back on the host port hanrel picked, which
	// the router still points at (userland-proxy is off: a DNAT flow).
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := rt.WaitHealthy(ctx, c.Addr, "", 90*time.Second); err != nil {
		t.Fatalf("d1 at %s not healthy after the docker restart: %v", c.Addr, err)
	}
	expectVersion(t, h, "version=1")

	h.setEnv(t, "VERSION", "2")
	h.deploy(t, "/api/projects/"+project+"/deploys", map[string]string{})
	expectVersion(t, h, "version=2")
	if err := stopServe(); err != nil {
		t.Fatalf("stop serve: %v", err)
	}
}

// TestEgressCheckDockerdNetns proves the dockerd namespace check on the real
// /proc: a state dir whose child is this test process (the host's network
// namespace) next to the real docker.pid fails closed.
func TestEgressCheckDockerdNetns(t *testing.T) {
	live := egress.Default()
	if err := live.Check(context.Background()); err != nil {
		t.Fatalf("real state: %v", err)
	}
	pid, err := os.ReadFile(filepath.Join(filepath.Dir(live.StateDir), "docker.pid"))
	if err != nil {
		t.Fatal(err)
	}
	run := t.TempDir()
	state := filepath.Join(run, "dockerd-rootless")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	for f, s := range map[string]string{filepath.Join(state, "child_pid"): strconv.Itoa(os.Getpid()), filepath.Join(run, "docker.pid"): string(pid)} {
		if err := os.WriteFile(f, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	err = egress.NS{StateDir: state}.Check(context.Background())
	if !errors.Is(err, egress.ErrMissing) || !strings.Contains(err.Error(), "dockerd (pid") {
		t.Fatalf("dockerd outside the checked namespace: err %v", err)
	}
	t.Logf("refused: %v", err)
}

var elementsRe = regexp.MustCompile(`elements = \{([^}]*)\}`)

// optinMembers lists @optin's elements.
func optinMembers(t *testing.T) string {
	t.Helper()
	out := mustNft(t, "list", "set", "inet", "hanrel_egress", "optin")
	if m := elementsRe.FindStringSubmatch(out); m != nil {
		return strings.Join(strings.Fields(strings.NewReplacer(",", " ", `"`, "").Replace(m[1])), " ")
	}
	return ""
}

// holdScript keeps one UDP flow (a ping every half second, each answered
// "pong") and one TCP connection (an HTTP request whose headers never end,
// one header line a second) open to $1, and prints TCPEND when the TCP
// connection ends.
const holdScript = `(while true; do echo ping; sleep 0.5; done) | nc -u "$1" 18082 &
(printf 'GET / HTTP/1.0\r\n'; while true; do printf 'X-Hold: 1\r\n'; sleep 1; done) | nc "$1" 18080
echo TCPEND
exec sleep 600
`

type heldConn struct {
	rt *runtime.Runtime
	id string
}

func (h heldConn) logs(t *testing.T) string {
	t.Helper()
	var out bytes.Buffer
	if err := h.rt.Logs(context.Background(), h.id, false, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// holdPrivate starts a container on network that holds a UDP flow and a TCP
// connection open to the private address ip, and waits until both work.
func holdPrivate(t *testing.T, rt *runtime.Runtime, network, ip string) heldConn {
	t.Helper()
	ctx := context.Background()
	c, err := rt.Run(ctx, runtime.RunSpec{Image: probeImage, Network: network, Cmd: []string{"sh", "-c", holdScript, "hold", ip}, Labels: map[string]string{"hanrel.test": "egress"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Stop(ctx, c.ID) })
	h := heldConn{rt, c.ID}
	time.Sleep(3 * time.Second)
	if out := h.logs(t); strings.Count(out, "pong") < 2 || strings.Contains(out, "TCPEND") {
		t.Fatalf("held connections not open while opted in: %q", out)
	}
	return h
}

// cut asserts the opt-out ended both held flows: the TCP connection is
// reset and no more pongs arrive.
func (h heldConn) cut(t *testing.T) {
	t.Helper()
	time.Sleep(3 * time.Second)
	before := h.logs(t)
	time.Sleep(3 * time.Second)
	after := h.logs(t)
	if !strings.Contains(after, "TCPEND") {
		t.Errorf("held TCP connection still open after opting out: %q", after)
	}
	if n, m := strings.Count(before, "pong"), strings.Count(after, "pong"); m != n {
		t.Errorf("held UDP flow still answered after opting out: %d -> %d pongs", n, m)
	}
}

// TestEgressOptIn drives the opt-in through the API: a private project's
// containers reach a private address that is not the host's (TCP and UDP),
// while cloud metadata and the host itself stay blocked; another project's
// network and a build step (docker0) still see private ranges blocked; set
// back to false, the PATCH itself takes the bridge out of @optin, with no
// deploy, the running app is blocked again, and connections it opened while
// opted in (TCP and UDP) are cut.
func TestEgressOptIn(t *testing.T) {
	dir := t.TempDir()
	h, out, stopServe := startServe(t, dir)
	t.Cleanup(func() { _ = stopServe() })
	lines := strings.Split(out.String(), "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[0], "Admin token") {
		t.Fatalf("serve printed no bootstrap token: %q", out.String())
	}
	h.token = lines[1]
	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": repo(t, "app"), "port": 3000}, &p)
	t.Cleanup(func() {
		_ = stopServe() // cleanup reads serve's store: stop it first
		cleanup(t, dir, p.ID)
		_, _ = nft(t, "flush", "set", "inet", "hanrel_egress", "optin")
	})
	h.setEnv(t, "VERSION", "1")
	rt := newRuntime(t)
	ip, nonhost := env(t, "EGRESS_PRIVATE_IP"), env(t, "EGRESS_NONHOST_IP")
	private := []target{
		{"tcp:" + nonhost + ":18080", true},
		{"udp:" + nonhost + ":18082", true},
		{"tcp:169.254.169.254:80", false},
		{"tcp:" + ip + ":18080", false}, // this host: Layer 2 (host-egress.nft)
		{"https://github.com/", true},
	}
	blocked := []target{
		{"tcp:" + nonhost + ":18080", false},
		{"udp:" + nonhost + ":18082", false},
		{"tcp:169.254.169.254:80", false},
		{"tcp:" + ip + ":18080", false},
		{"https://github.com/", true},
	}

	h.call(t, "PATCH", "/api/projects/"+project, map[string]bool{"privateEgress": true}, &p)
	if !p.PrivateEgress {
		t.Fatalf("PATCH returned %+v", p)
	}
	h.deploy(t, "/api/projects/"+project+"/deploys", map[string]string{})
	expectVersion(t, h, "version=1")
	br, err := rt.BridgeName(context.Background(), "hanrel-"+project)
	if err != nil {
		t.Fatal(err)
	}
	if got := optinMembers(t); got != br {
		t.Fatalf("@optin = %q, want %s", got, br)
	}
	checkProbe(t, probeOn(t, rt, "hanrel-"+project, private), private)
	held := holdPrivate(t, rt, "hanrel-"+project, nonhost)

	// Another project's network, and a build step while app is opted in.
	projectNet(t, rt)
	checkProbe(t, runtimeProbe(t, rt, blocked), blocked)
	checkProbe(t, buildProbe(t, "optinapi", blocked), blocked)
	// The golden table check ignores the member.
	TestEgressTableStructure(t)

	h.call(t, "PATCH", "/api/projects/"+project, map[string]bool{"privateEgress": false}, &p)
	if p.PrivateEgress {
		t.Fatalf("PATCH returned %+v", p)
	}
	if got := optinMembers(t); got != "" {
		t.Fatalf("@optin after opting out = %q", got)
	}
	checkProbe(t, probeOn(t, rt, "hanrel-"+project, blocked), blocked)
	held.cut(t)
	if err := stopServe(); err != nil {
		t.Fatalf("stop serve: %v", err)
	}
}
