//go:build integration

package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

// What Docker says of real containers that it restarts and that hanrel stops.
func TestExitsOfContainers(t *testing.T) {
	r, id := setup(t, alpineImage)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seen := make(chan Exits, 100)
	go func() { _, _ = r.Exits(ctx, time.Now(), func(x Exits) { seen <- x }) }()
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
	next := func(c Container, d time.Duration) (Exits, bool) {
		for end := time.After(d); ; {
			select {
			case x := <-seen:
				if x.ID == c.ID {
					return x, true
				}
			case <-end:
				return Exits{}, false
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
	if x, ok := next(crash, 20*time.Second); !ok || x.Code != 3 || x.Count != 1 || x.OutOfMemory+x.Killed != 0 || x.Deploy != "d_crash" || time.Since(x.At).Abs() > time.Minute {
		t.Errorf("a crash: %+v, %v", x, ok)
	}
	full := run("oom", "sleep 1; x=$(head -c 60000000 /dev/zero | tr '\\0' x); echo ${#x}")
	// Docker sometimes never says that it was memory (see KilledCode). Then it is
	// a kill, but never one more crash.
	if x, ok := next(full, 20*time.Second); !ok || x.Count != 1 || x.OutOfMemory+x.Killed != 1 {
		t.Errorf("out of memory: %+v, %v", x, ok)
	}

	// Every end counts, as Docker counts its restarts, and memory stays known.
	loop := run("loop", "[ -e /tmp/x ] && exit 1; touch /tmp/x; sleep 1; x=$(head -c 60000000 /dev/zero | tr '\\0' x); echo ${#x}")
	count, memory := 0, 0
	for count < 6 {
		x, ok := next(loop, 30*time.Second)
		if !ok {
			t.Fatalf("a crash loop: %d ends seen", count)
		}
		count, memory = count+x.Count, memory+x.OutOfMemory+x.Killed
	}
	res, err := r.cli.ContainerInspect(ctx, loop.ID, client.ContainerInspectOptions{})
	if err != nil || memory != 1 || res.Container.RestartCount-count < -1 || res.Container.RestartCount-count > 1 { // it goes on between the two looks
		t.Errorf("a crash loop: %d ends, %d for memory, Docker restarted it %d times, %v", count, memory, res.Container.RestartCount, err)
	}

	// hanrel stops one, and a stream is opened before it has ended.
	slow := run("slow", "trap 'sleep 3; exit 0' TERM; while true; do sleep 0.1; done")
	stopping := make(chan error, 1)
	go func() {
		secs := 20
		_, err := r.cli.ContainerStop(ctx, slow.ID, client.ContainerStopOptions{Timeout: &secs})
		stopping <- err
	}()
	time.Sleep(time.Second)
	late := make(chan Exits, 10)
	go func() { _, _ = r.Exits(ctx, time.Now(), func(x Exits) { late <- x }) }()
	if err := <-stopping; err != nil {
		t.Fatal(err)
	}
	for end := time.After(3 * time.Second); ; {
		select {
		case x := <-late:
			if x.ID == slow.ID {
				t.Errorf("a stop from before the stream: %+v", x)
			}
			continue
		case <-end:
		}
		break
	}
}
