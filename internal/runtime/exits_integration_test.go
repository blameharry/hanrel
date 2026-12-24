//go:build integration

package runtime

import (
	"context"
	"testing"
	"time"
)

// What Docker says of real containers that it restarts and that hanrel stops.
func TestExitsOfContainers(t *testing.T) {
	r, id := setup(t, alpineImage)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seen := make(chan Exit, 100)
	go func() { _ = r.Exits(ctx, time.Now(), func(x Exit) { seen <- x }) }()
	run := func(name, script string) Container {
		t.Helper()
		s := spec(id, alpineImage)
		s.Name, s.Port, s.StopGrace = s.Name+"-"+name, 0, time.Second
		s.Entrypoint = []string{"sh", "-c", script}
		s.Limits = &Limits{NanoCPUs: 1e9, MemoryBytes: 16 << 20, PIDs: 64}
		s.Labels["hanrel.deploy"] = "d_" + name
		c, err := r.Run(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	next := func(c Container, d time.Duration) (Exit, bool) {
		for end := time.After(d); ; {
			select {
			case x := <-seen:
				if x.ID == c.ID {
					return x, true
				}
			case <-end:
				return Exit{}, false
			}
		}
	}

	stopped := run("stopped", "sleep 60")
	if err := r.Stop(ctx, stopped.ID); err != nil {
		t.Fatal(err)
	}
	if x, ok := next(stopped, 3*time.Second); ok {
		t.Errorf("one hanrel stopped: %+v", x)
	}
	crash := run("crash", "sleep 1; exit 3")
	if x, ok := next(crash, 20*time.Second); !ok || x.Code != 3 || x.OutOfMemory || x.Deploy != "d_crash" || time.Since(x.At).Abs() > time.Minute {
		t.Errorf("a crash: %+v, %v", x, ok)
	}
	full := run("oom", "sleep 1; x=$(head -c 60000000 /dev/zero | tr '\\0' x); echo ${#x}")
	if x, ok := next(full, 20*time.Second); !ok || !x.OutOfMemory {
		t.Errorf("out of memory: %+v, %v", x, ok)
	}
}
