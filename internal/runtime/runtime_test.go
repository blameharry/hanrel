//go:build integration

package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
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
	if err := r.WaitHealthy(ctx, c.Addr, 10*time.Second); err != nil {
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
			err = r.WaitHealthy(ctx, c.Addr, 10*time.Second)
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
