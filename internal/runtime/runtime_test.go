//go:build integration

package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const (
	nginxImage  = "nginxinc/nginx-unprivileged:alpine"
	alpineImage = "alpine:3"
	testLabel   = "hanrel.test"
)

// setup returns a runtime and a unique id. Every container and network the
// test creates carries the label hanrel.test=<id>, and t.Cleanup removes them
// even when the test fails.
func setup(t *testing.T, images ...string) (*Runtime, string) {
	t.Helper()
	ctx := context.Background()
	r, err := New(ctx)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	id := hex.EncodeToString(b)
	t.Cleanup(func() {
		f := client.Filters{}.Add("label", testLabel+"="+id)
		cs, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: f})
		if err != nil {
			t.Errorf("cleanup list containers: %v", err)
		}
		for _, c := range cs.Items {
			if _, err := r.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
				t.Errorf("cleanup remove container: %v", err)
			}
		}
		ns, err := r.cli.NetworkList(ctx, client.NetworkListOptions{Filters: client.Filters{}.Add("name", "hanrel-test-"+id)})
		if err != nil {
			t.Errorf("cleanup list networks: %v", err)
		}
		for _, n := range ns.Items {
			if _, err := r.cli.NetworkRemove(ctx, n.ID, client.NetworkRemoveOptions{}); err != nil {
				t.Errorf("cleanup remove network: %v", err)
			}
		}
		_ = r.cli.Close()
	})
	for _, img := range images {
		if _, err := r.cli.ImageInspect(ctx, img); err == nil {
			continue
		}
		resp, err := r.cli.ImagePull(ctx, img, client.ImagePullOptions{})
		if err != nil {
			t.Fatalf("pull %s: %v", img, err)
		}
		if err := resp.Wait(ctx); err != nil {
			t.Fatalf("pull %s: %v", img, err)
		}
	}
	return r, id
}

func spec(id, img string) RunSpec {
	return RunSpec{
		Name:   "hanrel-test-" + id,
		Image:  img,
		Port:   8080,
		Labels: map[string]string{testLabel: id},
	}
}

func TestDaemonInfo(t *testing.T) {
	r, _ := setup(t)
	t.Logf("OCIRuntime=%q Rootless=%v SeccompProfile=%q", r.OCIRuntime(), r.Rootless(), r.SeccompProfile())
	if r.SeccompProfile() == "" {
		t.Fatal("SeccompProfile is empty: daemon reports no seccomp support")
	}
}

func TestRunHealthyStop(t *testing.T) {
	r, id := setup(t, nginxImage)
	ctx := context.Background()
	netName := "hanrel-test-" + id
	if err := r.EnsureNetwork(ctx, netName); err != nil {
		t.Fatalf("EnsureNetwork: %v", err)
	}
	if err := r.EnsureNetwork(ctx, netName); err != nil {
		t.Fatalf("EnsureNetwork twice: %v", err)
	}
	s := spec(id, nginxImage)
	s.Network = netName
	s.Env = map[string]string{"FOO": "bar"}
	c, err := r.Run(ctx, s)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.HasPrefix(c.Addr, "127.0.0.1:") || c.Addr == "127.0.0.1:0" {
		t.Fatalf("Addr = %q, want 127.0.0.1:<port>", c.Addr)
	}
	if err := r.WaitHealthy(ctx, c.Addr, "", Visitor{}, 10*time.Second); err != nil {
		t.Fatalf("WaitHealthy: %v", err)
	}
	got, running, err := r.Inspect(ctx, c.ID)
	if err != nil || !running || got.Addr != c.Addr {
		t.Fatalf("Inspect = %+v, %v, %v; want running at %s", got, running, err, c.Addr)
	}
	var logs bytes.Buffer
	if err := r.Logs(ctx, c.ID, false, &logs); err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if logs.Len() == 0 {
		t.Fatal("Logs returned nothing")
	}
	if err := r.Stop(ctx, c.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, running, err := r.Inspect(ctx, c.ID); err != nil || running {
		t.Fatalf("after Stop: running=%v err=%v", running, err)
	}
}

func TestHardening(t *testing.T) {
	r, id := setup(t, nginxImage)
	ctx := context.Background()
	c, err := r.Run(ctx, spec(id, nginxImage))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	res, err := r.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	hc := res.Container.HostConfig
	if !slices.Equal(hc.CapDrop, []string{"ALL"}) {
		t.Errorf("CapDrop = %v", hc.CapDrop)
	}
	if !slices.Contains(hc.SecurityOpt, "no-new-privileges:true") {
		t.Errorf("SecurityOpt = %v, missing no-new-privileges:true", hc.SecurityOpt)
	}
	for _, o := range hc.SecurityOpt {
		if strings.HasPrefix(o, "seccomp") {
			t.Errorf("SecurityOpt sets seccomp (%q); the daemon default must apply", o)
		}
	}
	if hc.PidsLimit == nil || *hc.PidsLimit != 512 {
		t.Errorf("PidsLimit = %v", hc.PidsLimit)
	}
	if hc.Memory != 1<<30 {
		t.Errorf("Memory = %d", hc.Memory)
	}
	if hc.MemorySwap != 1<<30 {
		t.Errorf("MemorySwap = %d, want equal to Memory so swap adds nothing", hc.MemorySwap)
	}
	if hc.NanoCPUs != 1e9 {
		t.Errorf("NanoCPUs = %d", hc.NanoCPUs)
	}
	if hc.Privileged {
		t.Error("Privileged = true")
	}
	if hc.NetworkMode == "host" {
		t.Error("NetworkMode = host")
	}
	if len(hc.Binds) != 0 || len(hc.Mounts) != 0 || len(res.Container.Mounts) != 0 {
		t.Errorf("mounts present: binds=%v mounts=%v", hc.Binds, res.Container.Mounts)
	}
	if hc.ReadonlyRootfs {
		t.Error("ReadonlyRootfs = true")
	}
	if hc.RestartPolicy.Name != "unless-stopped" {
		t.Errorf("RestartPolicy = %q", hc.RestartPolicy.Name)
	}
	if res.Container.Config.Labels["hanrel"] != "1" {
		t.Errorf("labels = %v, missing hanrel=1", res.Container.Config.Labels)
	}
	for _, bs := range hc.PortBindings {
		for _, b := range bs {
			if b.HostIP.String() != "127.0.0.1" {
				t.Errorf("port bound to %v, want 127.0.0.1", b.HostIP)
			}
		}
	}
}

func TestRunRefusesUnsafeSpecs(t *testing.T) {
	r, id := setup(t)
	ctx := context.Background()
	cases := map[string]func(*RunSpec){
		"cap SYS_ADMIN":  func(s *RunSpec) { s.CapAdd = []string{"SYS_ADMIN"} },
		"cap NET_ADMIN":  func(s *RunSpec) { s.CapAdd = []string{"CHOWN", "NET_ADMIN"} },
		"host network":   func(s *RunSpec) { s.Network = "host" },
		"none network":   func(s *RunSpec) { s.Network = "none" },
		"container net":  func(s *RunSpec) { s.Network = "container:abc" },
		"zero memory":    func(s *RunSpec) { s.Limits = &Limits{NanoCPUs: 1e9, PIDs: 512} },
		"negative pids":  func(s *RunSpec) { s.Limits = &Limits{NanoCPUs: 1e9, MemoryBytes: 1 << 30, PIDs: -1} },
		"port too large": func(s *RunSpec) { s.Port = 70000 },
	}
	for name, mutate := range cases {
		s := spec(id, nginxImage)
		mutate(&s)
		if _, err := r.Run(ctx, s); err == nil {
			t.Errorf("%s: Run succeeded, want error", name)
		}
	}
	cs, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", testLabel+"="+id)})
	if err != nil {
		t.Fatal(err)
	}
	if len(cs.Items) != 0 {
		t.Fatalf("%d containers created by refused specs", len(cs.Items))
	}
}

func TestCapAddAllowlist(t *testing.T) {
	r, id := setup(t, nginxImage)
	ctx := context.Background()
	s := spec(id, nginxImage)
	s.CapAdd = []string{"SYS_ADMIN"}
	if _, err := r.Run(ctx, s); err == nil {
		t.Fatal("Run with SYS_ADMIN succeeded")
	}
	cs, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", testLabel+"="+id)})
	if err != nil {
		t.Fatal(err)
	}
	if len(cs.Items) != 0 {
		t.Fatalf("container created despite refused CapAdd")
	}
	s.CapAdd = []string{"CHOWN", "SETUID", "SETGID", "FOWNER", "DAC_OVERRIDE"}
	c, err := r.Run(ctx, s)
	if err != nil {
		t.Fatalf("Run with allowed caps: %v", err)
	}
	res, err := r.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, c := range res.Container.HostConfig.CapAdd {
		got = append(got, strings.TrimPrefix(c, "CAP_"))
	}
	slices.Sort(got)
	want := slices.Sorted(slices.Values(s.CapAdd))
	if !slices.Equal(got, want) {
		t.Errorf("CapAdd = %v", res.Container.HostConfig.CapAdd)
	}
}

func TestStopMissingIsNil(t *testing.T) {
	r, _ := setup(t)
	if err := r.Stop(context.Background(), "hanrel-does-not-exist"); err != nil {
		t.Fatalf("Stop missing: %v", err)
	}
	if _, running, err := r.Inspect(context.Background(), "hanrel-does-not-exist"); err != nil || running {
		t.Fatalf("Inspect missing: running=%v err=%v", running, err)
	}
}

func TestWaitHealthyFailsOnExit(t *testing.T) {
	r, id := setup(t, alpineImage)
	ctx := context.Background()
	// "false" usually dies before Run reads its port, so either Run or
	// WaitHealthy may report it. The delayed exit always reaches WaitHealthy.
	for i, cmd := range [][]string{{"false"}, {"sh", "-c", "sleep 1; exit 1"}} {
		s := spec(id, alpineImage)
		s.Name += "-" + string(rune('a'+i))
		s.Cmd = cmd
		start := time.Now()
		c, err := r.Run(ctx, s)
		if err == nil {
			err = r.WaitHealthy(ctx, c.Addr, "", Visitor{}, 10*time.Second)
			if err == nil {
				t.Fatalf("%v: WaitHealthy succeeded for an exiting container", cmd)
			}
		} else if i == 1 {
			t.Fatalf("%v: Run: %v", cmd, err)
		} else {
			// Run's error path must not leave the restart looping container behind.
			f := client.Filters{}.Add("label", testLabel+"="+id).Add("name", s.Name)
			cs, lerr := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: f})
			if lerr != nil || len(cs.Items) != 0 {
				t.Fatalf("%v: Run failed but left %d containers (err %v)", cmd, len(cs.Items), lerr)
			}
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Fatalf("%v: failure took %v, want under 3s", cmd, d)
		}
		t.Logf("%v: failed in %v: %v", cmd, time.Since(start), err)
	}
}

func TestStopRemovesVolumes(t *testing.T) {
	r, id := setup(t, alpineImage)
	ctx := context.Background()
	img := "hanrel-test-volume:" + id
	build := exec.CommandContext(ctx, "docker", "build", "-q", "-t", img, "-") //nolint:gosec // img is a fixed prefix plus a random hex id, never user input
	build.Stdin = strings.NewReader("FROM " + alpineImage + "\nVOLUME /data\n")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("docker build: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = r.RemoveImage(ctx, img) })
	s := spec(id, img)
	s.Port = 0
	s.Cmd = []string{"sh", "-c", "trap 'exit 0' TERM; sleep 300 & wait"}
	c, err := r.Run(ctx, s)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	res, err := r.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var vols []string
	for _, m := range res.Container.Mounts {
		vols = append(vols, m.Name)
	}
	if len(vols) == 0 {
		t.Fatal("test image declared no anonymous volume")
	}
	if err := r.Stop(ctx, c.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	for _, v := range vols {
		if _, err := r.cli.VolumeInspect(ctx, v, client.VolumeInspectOptions{}); !cerrdefs.IsNotFound(err) {
			_, _ = r.cli.VolumeRemove(ctx, v, client.VolumeRemoveOptions{Force: true})
			t.Errorf("volume %s survived Stop (inspect err %v)", v, err)
		}
	}
}

// A restart (unless-stopped after a crash or a daemon restart) must keep the
// published address, or the router would keep a dead upstream.
func TestRestartKeepsAddr(t *testing.T) {
	r, id := setup(t, nginxImage)
	ctx := context.Background()
	c, err := r.Run(ctx, spec(id, nginxImage))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for i := range 3 {
		if _, err := r.cli.ContainerRestart(ctx, c.ID, client.ContainerRestartOptions{}); err != nil {
			t.Fatalf("restart: %v", err)
		}
		got, running, err := r.Inspect(ctx, c.ID)
		if err != nil || !running || got.Addr != c.Addr {
			t.Fatalf("after restart %d: Inspect = %+v, %v, %v; want running at %s", i, got, running, err, c.Addr)
		}
	}
}

// onceImage is pinned by index digest, like every image hanrel names.
const onceImage = "alpine:3.23.8@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2"

// onceContainers lists containers labeled hanrel.role=once. The runtime
// tests are not parallel, so any found belong to the test running.
func onceContainers(t *testing.T, r *Runtime) []container.Summary {
	t.Helper()
	cs, err := r.cli.ContainerList(context.Background(), client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "hanrel.role=once")})
	if err != nil {
		t.Fatal(err)
	}
	return cs.Items
}

// inspectOnce runs s in the background and returns the HostConfig of its
// container while it runs, then waits for RunOnce to return.
func inspectOnce(t *testing.T, r *Runtime, s OnceSpec) *container.HostConfig {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, err := r.RunOnce(context.Background(), s, io.Discard); done <- err }()
	defer func() {
		if err := <-done; err != nil {
			t.Errorf("RunOnce: %v", err)
		}
	}()
	for range 100 {
		if cs := onceContainers(t, r); len(cs) > 0 {
			res, err := r.cli.ContainerInspect(context.Background(), cs[0].ID, client.ContainerInspectOptions{})
			if err != nil {
				t.Fatalf("inspect: %v", err)
			}
			if l := res.Container.Config.Labels; l["hanrel"] != "1" || l["hanrel.role"] != "once" {
				t.Errorf("labels = %v", l)
			}
			return res.Container.HostConfig
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("no once container appeared")
	return nil
}

func TestRunOnceHardening(t *testing.T) {
	r, _ := setup(t, onceImage)
	var log bytes.Buffer
	exit, err := r.RunOnce(context.Background(), OnceSpec{Image: onceImage, Cmd: []string{"sh", "-c", "cat /proc/self/status; ip route || true; touch /x"}}, &log)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	out := log.String()
	if exit == 0 {
		t.Errorf("exit = 0, want non-zero (touch on a read-only rootfs)\n%s", out)
	}
	for _, want := range []string{"CapEff:\t0000000000000000", "NoNewPrivs:\t1"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "default") {
		t.Errorf("container has a default route:\n%s", out)
	}

	hc := inspectOnce(t, r, OnceSpec{Image: onceImage, Cmd: []string{"sleep", "2"}})
	if hc.NetworkMode != "none" {
		t.Errorf("NetworkMode = %q, want none", hc.NetworkMode)
	}
	if !hc.ReadonlyRootfs {
		t.Error("ReadonlyRootfs = false")
	}
	if hc.PidsLimit == nil || *hc.PidsLimit != 512 {
		t.Errorf("PidsLimit = %v", hc.PidsLimit)
	}
	if hc.Memory != 1<<30 || hc.MemorySwap != 1<<30 || hc.NanoCPUs != 1e9 {
		t.Errorf("limits = %d/%d/%d", hc.Memory, hc.MemorySwap, hc.NanoCPUs)
	}
	if !slices.Equal(hc.CapDrop, []string{"ALL"}) || len(hc.CapAdd) != 0 {
		t.Errorf("CapDrop = %v CapAdd = %v", hc.CapDrop, hc.CapAdd)
	}
	if !slices.Contains(hc.SecurityOpt, "no-new-privileges:true") || hc.Privileged {
		t.Errorf("SecurityOpt = %v Privileged = %v", hc.SecurityOpt, hc.Privileged)
	}
	if len(onceContainers(t, r)) != 0 {
		t.Error("once container left behind")
	}
}

// The planner needs the default bridge and a writable rootfs; both are
// opt-in and nothing else is loosened.
func TestRunOnceBridgeWritable(t *testing.T) {
	r, _ := setup(t, onceImage)
	var log bytes.Buffer
	exit, err := r.RunOnce(context.Background(), OnceSpec{Image: onceImage, Network: "bridge", WritableRootfs: true, Cmd: []string{"sh", "-c", "touch /x && ip route"}}, &log)
	if err != nil || exit != 0 {
		t.Fatalf("RunOnce = %d, %v\n%s", exit, err, log.String())
	}
	if !strings.Contains(log.String(), "default") {
		t.Errorf("bridge container has no default route:\n%s", log.String())
	}
	hc := inspectOnce(t, r, OnceSpec{Image: onceImage, Network: "bridge", WritableRootfs: true, Cmd: []string{"sleep", "2"}})
	if hc.NetworkMode != "bridge" || hc.ReadonlyRootfs {
		t.Errorf("NetworkMode = %q ReadonlyRootfs = %v", hc.NetworkMode, hc.ReadonlyRootfs)
	}
	if !slices.Equal(hc.CapDrop, []string{"ALL"}) || !slices.Contains(hc.SecurityOpt, "no-new-privileges:true") {
		t.Errorf("CapDrop = %v SecurityOpt = %v", hc.CapDrop, hc.SecurityOpt)
	}
}

func TestRunOnceBinds(t *testing.T) {
	r, _ := setup(t, onceImage)
	ctx := context.Background()
	ro, rw := t.TempDir(), t.TempDir()
	// Like planRailpack's out dir: under rootful Docker the container's root
	// has no CAP_DAC_OVERRIDE and is not the dir's owner, so a 0755 dir is
	// read only to it. (Rootless and Docker Desktop's file sharing map the
	// owner, which hid this locally.)
	if err := os.Chmod(rw, 0o777); err != nil { //nolint:gosec // G302: the container's uid must write here
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ro, "in"), []byte("hello"), 0o644); err != nil { //nolint:gosec // the container must read it
		t.Fatal(err)
	}
	var log bytes.Buffer
	s := OnceSpec{
		Image: onceImage,
		Binds: []string{ro + ":/src:ro", rw + ":/out:rw"},
		Tmpfs: map[string]string{"/root": "size=64m,mode=0700"},
		Env:   []string{"HOME=/root"},
		Cmd:   []string{"sh", "-c", "cat /src/in && ! touch /src/y && cp /src/in /out/copy && touch $HOME/z"},
	}
	exit, err := r.RunOnce(ctx, s, &log)
	if err != nil || exit != 0 {
		t.Fatalf("RunOnce = %d, %v\n%s", exit, err, log.String())
	}
	if !strings.Contains(log.String(), "hello") {
		t.Errorf("ro bind not readable:\n%s", log.String())
	}
	if b, err := os.ReadFile(filepath.Join(rw, "copy")); err != nil || string(b) != "hello" { //nolint:gosec // G304: our temp dir
		t.Errorf("rw bind: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(ro, "y")); err == nil {
		t.Error("write through the ro bind reached the host")
	}
	for _, b := range []string{"rel/dir:/src:ro", ro + ",x:/src:ro", ro + "/../x:/src:ro", ro + ":/src:rx", ro + ":/src", filepath.Join(ro, "missing") + ":/src:ro"} {
		if _, err := r.RunOnce(ctx, OnceSpec{Image: onceImage, Cmd: []string{"true"}, Binds: []string{b}}, io.Discard); err == nil {
			t.Errorf("bind %q accepted", b)
		}
	}
	if _, err := r.RunOnce(ctx, OnceSpec{Image: onceImage, Cmd: []string{"true"}, Network: "host"}, io.Discard); err == nil {
		t.Error("network host accepted")
	}
	if n := len(onceContainers(t, r)); n != 0 {
		t.Errorf("%d once containers left", n)
	}
}

func TestRunOnceCancelRemoves(t *testing.T) {
	r, _ := setup(t, onceImage)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(time.Second, cancel)
	start := time.Now()
	_, err := r.RunOnce(ctx, OnceSpec{Image: onceImage, Cmd: []string{"sleep", "60"}}, io.Discard)
	if err == nil {
		t.Error("RunOnce succeeded after cancel")
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("RunOnce returned after %v", d)
	}
	if n := len(onceContainers(t, r)); n != 0 {
		t.Errorf("%d once containers left after cancel", n)
	}
}

func TestImageID(t *testing.T) {
	r, _ := setup(t, onceImage)
	ctx := context.Background()
	if id, err := r.ImageID(ctx, onceImage); err != nil || !strings.HasPrefix(id, "sha256:") {
		t.Errorf("ImageID(alpine) = %q, %v", id, err)
	}
	if _, err := r.ImageID(ctx, "hanrel-internal/nope:x"); err == nil {
		t.Error("ImageID of a missing image succeeded")
	}
}

// BridgeName is the interface Docker gives a user bridge network: br- and
// the first 12 hex of its ID, which is what the egress @optin set holds.
func TestBridgeName(t *testing.T) {
	r, id := setup(t)
	ctx := context.Background()
	name := "hanrel-test-" + id
	if err := r.EnsureNetwork(ctx, name); err != nil {
		t.Fatal(err)
	}
	res, err := r.cli.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.BridgeName(ctx, name)
	if err != nil || got != "br-"+res.Network.ID[:12] {
		t.Fatalf("BridgeName = %q, %v; network ID %s", got, err, res.Network.ID)
	}
	if _, err := r.BridgeName(ctx, "hanrel-test-missing-"+id); !cerrdefs.IsNotFound(err) {
		t.Fatalf("missing network: err %v, want not found", err)
	}
}

// Stop only removes containers hanrel created (label hanrel=1), even when
// asked by name.
func TestStopRefusesForeignContainer(t *testing.T) {
	r, id := setup(t, alpineImage)
	ctx := context.Background()
	name := "hanrel-test-" + id + "-foreign"
	res, err := r.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:   name,
		Config: &container.Config{Image: alpineImage, Cmd: []string{"sleep", "300"}, Labels: map[string]string{testLabel: id}},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	err = r.Stop(ctx, name)
	if err == nil || !strings.Contains(err.Error(), "hanrel=1") {
		t.Fatalf("Stop foreign = %v, want an error naming the hanrel=1 label", err)
	}
	if _, err := r.cli.ContainerInspect(ctx, res.ID, client.ContainerInspectOptions{}); err != nil {
		t.Fatalf("foreign container removed: %v", err)
	}
}

// RunSpec.Entrypoint replaces the image's entrypoint and command, an empty one
// keeps both, and a health path must answer under 400.
func TestEntrypointAndHealthPath(t *testing.T) {
	r, id := setup(t, nginxImage)
	ctx := context.Background()
	s := spec(id, nginxImage)
	s.Entrypoint = []string{"nginx", "-g", "daemon off; error_log /dev/stderr notice;"} // one argument with spaces and ';'
	c, err := r.Run(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.WaitHealthy(ctx, c.Addr, "/index.html", Visitor{}, 10*time.Second); err != nil {
		t.Fatalf("health path: %v", err)
	}
	if err := r.WaitHealthy(ctx, c.Addr, "/missing", Visitor{}, time.Second); err == nil {
		t.Fatal("a 404 on the health path passed")
	}
	res, err := r.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
	if err != nil || !slices.Equal(res.Container.Config.Entrypoint, s.Entrypoint) || len(res.Container.Config.Cmd) != 0 {
		t.Fatalf("config = %+v, %v", res.Container.Config, err)
	}

	img, err := r.cli.ImageInspect(ctx, nginxImage)
	if err != nil {
		t.Fatal(err)
	}
	s.Name, s.Entrypoint = s.Name+"-b", []string{}
	if c, err = r.Run(ctx, s); err != nil {
		t.Fatal(err)
	}
	res, err = r.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
	if err != nil || !slices.Equal(res.Container.Config.Entrypoint, img.Config.Entrypoint) {
		t.Fatalf("entrypoint = %v, want the image's %v (%v)", res.Container.Config.Entrypoint, img.Config.Entrypoint, err)
	}
}
