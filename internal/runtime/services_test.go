//go:build integration

package runtime

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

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
		if err := r.WaitPort(ctx, c.ID, netName, 8080, path, 20*time.Second); err != nil {
			t.Fatalf("WaitPort(%q): %v", path, err)
		}
	}
	if err := r.WaitPort(ctx, c.ID, netName, 8080, "/missing", 2*time.Second); err == nil {
		t.Fatal("a 404 health path passed")
	}
	if err := r.WaitPort(ctx, c.ID, netName, 8081, "", 2*time.Second); err == nil {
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
		start := time.Now()
		if err := r.Stop(ctx, c.ID); err != nil || time.Since(start) > 8*time.Second {
			t.Errorf("stop took %v with a 1 s grace: %v", time.Since(start), err)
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
