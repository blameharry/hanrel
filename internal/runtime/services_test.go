//go:build integration

package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

// A private service publishes nothing, is probed on its network, and is
// reachable there by its service name only.
func TestPrivateServiceByName(t *testing.T) {
	r, id := setup(t, nginxImage)
	ctx := context.Background()
	netName := "hanrel-test-" + id
	if err := r.EnsureNetwork(ctx, netName); err != nil {
		t.Fatal(err)
	}
	s := spec(id, nginxImage)
	s.Network, s.Port, s.Aliases = netName, 0, []string{"api"}
	c, err := r.Run(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	if got, running, err := r.Inspect(ctx, c.ID); err != nil || !running || got.Addr != "" {
		t.Fatalf("inspect = %+v %v %v, want no published address", got, running, err)
	}
	for _, path := range []string{"", "/index.html"} {
		if err := r.WaitPort(ctx, c.ID, netName, 8080, path, "api:8080", 20*time.Second); err != nil {
			t.Fatalf("WaitPort(%q): %v", path, err)
		}
	}
	if err := r.WaitPort(ctx, c.ID, netName, 8080, "/missing", "api:8080", 2*time.Second); err == nil {
		t.Fatal("a 404 health path passed")
	}
	if err := r.WaitPort(ctx, c.ID, netName, 8081, "", "api:8080", 2*time.Second); err == nil {
		t.Fatal("a closed port passed")
	}

	probe, err := r.helper(ctx, netName, "65534:65534", []string{"sleep", "60"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.discard(ctx, probe)
	if ok, err := r.exec(ctx, probe, []string{"wget", "-q", "-T", "5", "-O", "/dev/null", "http://api:8080/"}); err != nil || !ok {
		t.Fatalf("api by name on its network: %v %v", ok, err)
	}
	other, err := r.helper(ctx, "bridge", "65534:65534", []string{"sleep", "60"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.discard(ctx, other)
	if ok, _ := r.exec(ctx, other, []string{"wget", "-q", "-T", "3", "-O", "/dev/null", "http://api:8080/"}); ok {
		t.Fatal("api resolves outside its network")
	}
}

func TestWaitUp(t *testing.T) {
	r, id := setup(t, alpineImage)
	ctx := context.Background()
	for i, tc := range []struct {
		cmd []string
		ok  bool
	}{{[]string{"sleep", "30"}, true}, {[]string{"sh", "-c", "sleep 0.5; exit 0"}, false}} {
		s := spec(id, alpineImage)
		s.Name += string(rune('a' + i))
		s.Port, s.Entrypoint, s.StopGrace = 0, tc.cmd, time.Second
		c, err := r.Run(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.WaitUp(ctx, c.ID, 2*time.Second); (err == nil) != tc.ok {
			t.Errorf("%v: %v", tc.cmd, err)
		}
		// The setting, not how long Stop takes: a busy daemon needs half a
		// minute for any stop.
		res, err := r.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
		if err != nil || res.Container.Config.StopTimeout == nil || *res.Container.Config.StopTimeout != 1 {
			t.Errorf("stop grace of 1 s not set: %+v %v", res.Container.Config, err)
		}
		if err := r.Stop(ctx, c.ID); err != nil {
			t.Error(err)
		}
	}
}

// A disk is writable by a non root image user, survives its container, and is
// removed only by RemoveVolume.
func TestDisk(t *testing.T) {
	r, id := setup(t, alpineImage)
	ctx := context.Background()
	vol := "hanrel-test-" + id
	t.Cleanup(func() {
		_, _ = r.cli.VolumeRemove(ctx, vol, client.VolumeRemoveOptions{Force: true})
		_, _ = r.cli.VolumeRemove(ctx, vol+"-foreign", client.VolumeRemoveOptions{Force: true})
	})
	run := func(name, img, script string) string {
		t.Helper()
		s := spec(id, img)
		s.Name += name
		s.Port, s.Entrypoint, s.Volume = 0, []string{"sh", "-c", script + "; echo done; exec sleep 60"}, &Volume{Name: vol, Path: "/data"}
		s.StopGrace = time.Second
		c, err := r.Run(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		var log bytes.Buffer
		for deadline := time.Now().Add(10 * time.Second); !strings.Contains(log.String(), "done"); time.Sleep(100 * time.Millisecond) {
			log.Reset()
			if err := r.Logs(ctx, c.ID, false, &log); err != nil || time.Now().After(deadline) {
				t.Fatalf("log %q: %v", log.String(), err)
			}
		}
		if err := r.Stop(ctx, c.ID); err != nil {
			t.Fatal(err)
		}
		return log.String()
	}
	if out := run("-a", nginxImage, "id -u; echo kept > /data/f"); strings.HasPrefix(out, "0\n") || strings.Contains(out, "denied") {
		t.Fatalf("write as a non root user: %s", out)
	}
	if out := run("-b", alpineImage, "cat /data/f"); !strings.Contains(out, "kept") {
		t.Fatalf("second container read %q", out)
	}
	if has, err := r.VolumeExists(ctx, vol); err != nil || !has {
		t.Fatalf("exists = %v %v", has, err)
	}
	if err := r.RemoveVolume(ctx, vol); err != nil {
		t.Fatal(err)
	}
	if has, err := r.VolumeExists(ctx, vol); err != nil || has {
		t.Fatalf("after remove: %v %v", has, err)
	}
	if err := r.RemoveVolume(ctx, vol); err != nil {
		t.Fatalf("remove a missing volume: %v", err)
	}

	// A volume hanrel did not make is never mounted or removed.
	if _, err := r.cli.VolumeCreate(ctx, client.VolumeCreateOptions{Name: vol + "-foreign"}); err != nil {
		t.Fatal(err)
	}
	s := spec(id, alpineImage)
	s.Name += "-c"
	s.Volume = &Volume{Name: vol + "-foreign", Path: "/data"}
	if _, err := r.Run(ctx, s); err == nil {
		t.Fatal("mounted a foreign volume")
	}
	if err := r.RemoveVolume(ctx, vol+"-foreign"); err == nil {
		t.Fatal("removed a foreign volume")
	}
}

// A job runs once with the user container hardening, returns its exit code
// and output, gets SIGTERM when its context ends, and never leaves a container.
func TestRunJob(t *testing.T) {
	r, id := setup(t, alpineImage)
	job := func(name, script string) RunSpec {
		s := spec(id, alpineImage)
		s.Name += name
		s.Port, s.Entrypoint, s.StopGrace = 0, []string{"sh", "-c", script}, 3*time.Second
		return s
	}
	var log bytes.Buffer
	exit, err := r.RunJob(context.Background(), job("-a", "grep -E 'CapEff|NoNewPrivs|Seccomp:' /proc/self/status; echo err >&2; exit 7"), &log)
	if err != nil || exit != 7 {
		t.Fatalf("exit %d, %v", exit, err)
	}
	want := []string{"CapEff:\t0000000000000000", "NoNewPrivs:\t1", "err"}
	if r.SeccompProfile() != "unconfined" { // Docker Desktop's default; CI's daemons have the builtin one
		want = append(want, "Seccomp:\t2")
	}
	for _, want := range want {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log has no %q:\n%s", want, log.String())
		}
	}

	log.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	_, err = r.RunJob(ctx, job("-b", "trap 'echo bye; exit 0' TERM; echo up; while :; do sleep 0.1; done"), &log)
	if err == nil || !strings.Contains(log.String(), "bye") || time.Since(start) > 10*time.Second {
		t.Fatalf("timed out job: %v after %v, log %q", err, time.Since(start), log.String())
	}
	cs, err := r.cli.ContainerList(context.Background(), client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", testLabel+"="+id)})
	if err != nil || len(cs.Items) != 0 {
		t.Fatalf("%d containers left, %v", len(cs.Items), err)
	}
}

const redisImage = "redis:7-alpine" // declares VOLUME /data

// An image's VOLUMEs become empty scratch volumes any user can write, which go
// with the container, unless the service's disk is mounted there.
func TestImageVolumes(t *testing.T) {
	r, id := setup(t, redisImage)
	ctx := context.Background()
	disk := "hanrel-test-" + id
	t.Cleanup(func() { _, _ = r.cli.VolumeRemove(ctx, disk, client.VolumeRemoveOptions{Force: true}) })
	s := spec(id, redisImage)
	s.Port, s.StopGrace = 0, time.Second
	s.Entrypoint = []string{"sh", "-c", "echo x > /data/f && stat -c '%a' /data; exec sleep 60"}
	scratch := s.Name + "-v0"
	c, err := r.Run(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
	if err != nil || len(res.Container.Mounts) != 1 || res.Container.Mounts[0].Name != scratch || res.Container.Mounts[0].Destination != "/data" {
		t.Fatalf("mounts = %+v %v", res.Container.Mounts, err)
	}
	var log bytes.Buffer
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(log.String(), "777"); time.Sleep(100 * time.Millisecond) {
		log.Reset()
		if err := r.Logs(ctx, c.ID, false, &log); err != nil || time.Now().After(deadline) {
			t.Fatalf("log %q %v", log.String(), err)
		}
	}
	if err := r.Stop(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if has, err := r.VolumeExists(ctx, scratch); err != nil || has {
		t.Fatalf("scratch volume after the stop: %v %v", has, err)
	}

	// The disk takes the place of the VOLUME; one around it is refused.
	s.Volume = &Volume{Name: disk, Path: "/data"}
	if c, err = r.Run(ctx, s); err != nil {
		t.Fatal(err)
	}
	if res, err = r.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{}); err != nil || len(res.Container.Mounts) != 1 || res.Container.Mounts[0].Name != disk {
		t.Fatalf("mounts = %+v %v", res.Container.Mounts, err)
	}
	// While it runs nothing else gets the disk, whatever the caller thinks.
	second := s
	second.Name += "-b"
	if _, err := r.Run(ctx, second); err == nil || !strings.Contains(err.Error(), "in use by container "+s.Name) {
		t.Fatalf("second container on one disk: %v", err)
	}
	if err := r.Stop(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if c, err = r.Run(ctx, second); err != nil {
		t.Fatalf("after the stop: %v", err)
	}
	if err := r.Stop(ctx, c.ID); err != nil {
		t.Fatal(err)
	}

	// A crash leaves a volume without its container: the sweep takes it once it
	// is old, and never one whose container may still be coming.
	if err := r.ensureVolume(ctx, scratch, "", map[string]string{scratchLabel: s.Name}); err != nil {
		t.Fatal(err)
	}
	sweepOwn(t, r, scratch, scratchAge, true, false)
	sweepOwn(t, r, disk, 0, true, false)
	// Nor one of an app the database does not know, however old.
	r.Spent = func(name string) (bool, error) { return name != s.Name, nil }
	sweepOwn(t, r, scratch, 0, true, false)
	r.Spent = func(string) (bool, error) { return true, nil }
	sweepOwn(t, r, scratch, 0, true, true)
}

// sweepOwn judges one volume of the test's own. Never Volumes with a short age:
// it would take volumes that containers of other tests on this daemon are about
// to use.
func sweepOwn(t *testing.T, r *Runtime, name string, age time.Duration, wantOurs, wantSwept bool) {
	t.Helper()
	v, err := r.cli.VolumeInspect(context.Background(), name, client.VolumeInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ours, swept := r.sweepScratch(context.Background(), v.Volume, age)
	has, err := r.VolumeExists(context.Background(), name)
	if ours != wantOurs || swept != wantSwept || err != nil || has == wantSwept {
		t.Fatalf("%s at age %v: ours %v, swept %v, exists %v (%v)", name, age, ours, swept, has, err)
	}
}

// A scratch volume that lost its label (Docker makes one again without it) is
// still removed with its container and by the sweep, and does not keep the
// container from starting again. A stranger's volume is never touched.
func TestScratchWithoutLabel(t *testing.T) {
	r, id := setup(t, redisImage)
	ctx := context.Background()
	s := spec(id, redisImage)
	s.Name = "hanrel-test-" + id + "-d_" + strings.Repeat(id, 3)
	s.Port, s.StopGrace, s.Entrypoint = 0, time.Second, []string{"sleep", "60"}
	scratch, stranger := s.Name+"-v0", "hanrel-test-"+id+"-v0"
	bare := func(name string) {
		t.Helper()
		if _, err := r.cli.VolumeCreate(ctx, client.VolumeCreateOptions{Name: name}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = r.cli.VolumeRemove(ctx, name, client.VolumeRemoveOptions{Force: true}) })
	}
	gone := func(when string) {
		t.Helper()
		if has, err := r.VolumeExists(ctx, scratch); err != nil || has {
			t.Fatalf("%s: %v %v", when, has, err)
		}
	}
	bare(scratch)
	bare(stranger)
	c, err := r.Run(ctx, s)
	if err != nil {
		t.Fatalf("start over a leftover: %v", err)
	}
	if err := r.Stop(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	gone("after Stop")
	bare(scratch)
	r.dropScratch(ctx, s.Name, []mount.Mount{{Type: mount.TypeVolume, Source: scratch}})
	gone("dropped without its label")

	bare(scratch)
	sweepOwn(t, r, scratch, scratchAge, true, false)
	sweepOwn(t, r, scratch, 0, true, true)
	sweepOwn(t, r, stranger, 0, false, false)
}

// Like the web health check, the probe takes a redirect as healthy and does
// not follow it.
func TestWaitPortRedirect(t *testing.T) {
	r, id := setup(t, alpineImage)
	ctx := context.Background()
	netName := "hanrel-test-" + id
	if err := r.EnsureNetwork(ctx, netName); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		status string
		ok     bool
	}{{"302 Found", true}, {"404 Not Found", false}} {
		s := spec(id, alpineImage)
		s.Name += string(rune('a' + i))
		s.Network, s.Port, s.StopGrace = netName, 0, time.Second
		s.Entrypoint = []string{"sh", "-c", `while true; do printf 'HTTP/1.1 ` + tc.status + `\r\nLocation: http://192.0.2.1/\r\nContent-Length: 0\r\nConnection: close\r\n\r\n' | nc -l -p 8080; done`}
		c, err := r.Run(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.WaitPort(ctx, c.ID, netName, 8080, "/health", "api:8080", 4*time.Second); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.status, err)
		}
	}
}

func asUnhealthy(err error) *UnhealthyError {
	if e, ok := errors.AsType[*UnhealthyError](err); ok {
		return e
	}
	return &UnhealthyError{}
}

// A private service that refuses unknown hosts is asked by the name its
// siblings use, at the address of its own container.
func TestWaitPortHost(t *testing.T) {
	r, id := setup(t, alpineImage)
	ctx := context.Background()
	netName := "hanrel-test-" + id
	if err := r.EnsureNetwork(ctx, netName); err != nil {
		t.Fatal(err)
	}
	s := spec(id, alpineImage)
	s.Network, s.Port, s.StopGrace = netName, 0, time.Second // no alias: the name does not resolve
	s.Entrypoint = []string{"sh", "-c", `cat >/tmp/answer <<'END'
#!/bin/sh
code=400
while read -r line; do
  line=$(printf %s "$line" | tr -d '\r')
  [ -n "$line" ] || break
  [ "$line" = "Host: api:8080" ] && code=200
done
printf 'HTTP/1.1 %s x\r\nContent-Length: 0\r\nConnection: close\r\n\r\n' "$code"
END
chmod +x /tmp/answer; exec nc -lk -p 8080 -e /tmp/answer`}
	c, err := r.Run(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.WaitPort(ctx, c.ID, netName, 8080, "/healthz", "api:8080", 20*time.Second); err != nil {
		t.Errorf("by its name: %v", err)
	}
	if err := r.WaitPort(ctx, c.ID, netName, 8080, "/healthz", "other:8080", 3*time.Second); err == nil || *asUnhealthy(err) != (UnhealthyError{Status: 400, Host: "other:8080"}) {
		t.Errorf("by another name, which it refuses: %v", err)
	}
}

// A private service that answers its health check with endless headers costs
// hanrel nothing and is judged by its status alone.
func TestWaitPortEndlessAnswer(t *testing.T) {
	r, id := setup(t, alpineImage)
	ctx := context.Background()
	netName := "hanrel-test-" + id
	if err := r.EnsureNetwork(ctx, netName); err != nil {
		t.Fatal(err)
	}
	s := spec(id, alpineImage)
	s.Network, s.Port, s.StopGrace = netName, 0, time.Second
	s.Entrypoint = []string{"sh", "-c", `while true; do { printf 'HTTP/1.1 500 no\r\nX: '; cat /dev/zero; } | nc -l -p 8080; done`}
	c, err := r.Run(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	var before, after goruntime.MemStats
	goruntime.ReadMemStats(&before)
	if err := r.WaitPort(ctx, c.ID, netName, 8080, "/", "api:8080", 5*time.Second); err == nil {
		t.Fatal("a 500 passed")
	}
	goruntime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; used > 64<<20 {
		t.Fatalf("the probe allocated %d MiB", used>>20)
	}
}

// What a container writes to its own file system counts, and goes with it.
func TestContainerSizes(t *testing.T) {
	r, id := setup(t, alpineImage)
	ctx := context.Background()
	s := spec(id, alpineImage)
	s.Port, s.StopGrace, s.Entrypoint = 0, time.Second, []string{"sh", "-c", "dd if=/dev/zero of=/tmp/x bs=1M count=8; sleep 60"}
	c, err := r.Run(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		sizes, err := r.ContainerSizes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n := sizes[c.ID]; n >= 8<<20 && n < 16<<20 {
			return
		} else if time.Now().After(end) {
			t.Fatalf("%d bytes, want about 8 MiB", n)
		}
	}
}

// A port that a host is still routed to is not given to a new container.
func TestRunAvoidsRoutedPorts(t *testing.T) {
	r, id := setup(t, nginxImage)
	s := spec(id, nginxImage)
	var refused []string
	s.Routed = func(addr string) bool {
		if len(refused) < 3 {
			refused = append(refused, addr)
			return true
		}
		return false
	}
	c, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if len(refused) != 3 || slices.Contains(refused, c.Addr) {
		t.Fatalf("runs on %s, refused %v", c.Addr, refused)
	}
}

// A frozen container that ignores SIGTERM does not write one more byte when it
// is killed. Stopped with a grace it would run again for all of that.
func TestHaltFrozenWriter(t *testing.T) {
	r, id := setup(t, alpineImage)
	ctx := context.Background()
	for _, kill := range []bool{true, false} {
		s := spec(id, alpineImage)
		s.Name += fmt.Sprint("-", kill)
		s.Port, s.StopGrace, s.Entrypoint = 0, time.Second, []string{"sh", "-c", `trap "" TERM; n=0; while [ $n -lt 300 ]; do dd if=/dev/zero bs=1M count=2 >>/tmp/x 2>/dev/null; n=$((n+1)); sleep 0.02; done; sleep 60`}
		c, err := r.Run(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		size := func() int64 {
			all, err := r.ContainerSizes(ctx)
			if err != nil {
				t.Fatal(err)
			}
			return all[c.ID]
		}
		for end := time.Now().Add(20 * time.Second); size() < 4<<20; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("it writes nothing")
			}
		}
		if err := r.Pause(ctx, c.ID); err != nil {
			t.Fatal(err)
		}
		frozen, grace := size(), time.Second
		if kill {
			grace = 0
		}
		if err := r.Halt(ctx, c.ID, grace); err != nil {
			t.Fatal(err)
		}
		if err := r.Halt(ctx, c.ID, grace); err != nil { // one that is stopped already
			t.Fatal(err)
		}
		if _, running, err := r.Inspect(ctx, c.ID); err != nil || running {
			t.Fatalf("kill %v: running %v, %v", kill, running, err)
		}
		if after := size(); (after == frozen) != kill {
			t.Fatalf("kill %v: %d bytes when it was frozen, %d after", kill, frozen, after)
		}
		if err := r.Stop(ctx, c.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Halt(ctx, "hanrel-test-none-"+id, 0); err != nil {
		t.Fatalf("a missing one: %v", err)
	}
}
