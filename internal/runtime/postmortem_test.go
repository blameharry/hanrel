//go:build integration

package runtime

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// What is known about containers that do not come up, from real ones.
func TestPostmortem(t *testing.T) {
	r, id := setup(t, alpineImage, nginxImage)
	ctx := context.Background()
	start := func(name, image string, port int, limits *Limits, cmd ...string) (Container, error) {
		t.Helper()
		s := spec(id, image)
		s.Name += "-" + name
		s.Port, s.Entrypoint, s.StopGrace, s.Limits = port, cmd, time.Second, limits
		return r.Run(ctx, s)
	}
	look := func(c Container) (Postmortem, string) {
		t.Helper()
		var log bytes.Buffer
		p, err := r.Postmortem(ctx, c.ID, 100, &log)
		if err != nil {
			t.Fatal(err)
		}
		return p, log.String()
	}

	for name, script := range map[string]string{"at once": "echo why; echo because >&2; exit 3", "later": "echo why; sleep 1; echo because >&2; exit 3"} {
		t.Run("exits "+name, func(t *testing.T) {
			c, err := start("exit-"+strings.ReplaceAll(name, " ", ""), alpineImage, 3000, nil, "sh", "-c", script)
			if err != nil || c.Addr == "" {
				t.Fatalf("Run = %+v, %v: the container must stay to be looked at", c, err)
			}
			if err := r.WaitHealthy(ctx, c.Addr, "", Visitor{}, 20*time.Second); !errors.Is(err, errExited) {
				t.Errorf("health: %v", err)
			}
			p, log := look(c)
			if !p.Exited || p.Code != 3 || (name == "later" && (p.After < 900*time.Millisecond || p.After > 10*time.Second)) || !strings.Contains(log, "why\n") || !strings.Contains(log, "because\n") {
				t.Errorf("%+v, output %q", p, log)
			}
			// Even once Docker has it running again.
			time.Sleep(1500 * time.Millisecond)
			if p, _ := look(c); !p.Exited || p.Code != 3 || p.Up > 5*time.Second {
				t.Errorf("after a restart: %+v", p)
			}
		})
	}
	t.Run("crashes over and over", func(t *testing.T) {
		c, err := start("loop", alpineImage, 3000, nil, "sh", "-c", "sleep 0.5; exit 7")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		for range 20 { // whether it runs or waits when Docker is asked
			if p, _ := look(c); !p.Exited || p.Code != 7 || p.Up > 5*time.Second {
				t.Errorf("%+v", p)
			}
			time.Sleep(200 * time.Millisecond)
		}
	})
	t.Run("command not found", func(t *testing.T) {
		_, err := start("missing", alpineImage, 3000, nil, "no-such-command", "--port", "3000")
		if e, ok := errors.AsType[*NotStartedError](err); !ok || e.Why != `command not found: the image has no "no-such-command"` {
			t.Errorf("Run: %v", err)
		}
		_, err = start("notexec", alpineImage, 3000, nil, "/etc/passwd")
		if e, ok := errors.AsType[*NotStartedError](err); !ok || !strings.Contains(e.Why, "not executable") {
			t.Errorf("a file that is not executable: %v", err)
		}
		s := spec(id, alpineImage)
		s.Name, s.Port, s.Entrypoint = s.Name+"-job", 0, []string{"no-such-command"}
		if _, err := r.RunJob(ctx, s, &bytes.Buffer{}); err == nil || !strings.HasPrefix(err.Error(), "command not found: ") {
			t.Errorf("RunJob: %v", err)
		}
	})
	t.Run("out of memory", func(t *testing.T) {
		small := &Limits{NanoCPUs: 1e9, MemoryBytes: 16 << 20, PIDs: 64}
		// The shell itself grows, so it is the main process that is ended.
		const fill = "echo filling; x=$(head -c 60000000 /dev/zero | tr '\\0' x); echo ${#x}"
		for name, tc := range map[string]struct {
			script string
			exited bool
		}{"at once": {fill, true}, "later": {"sleep 1; " + fill, true}, "a child of it": {"tail /dev/zero; echo went on; sleep 60", false}} {
			t.Run(name, func(t *testing.T) {
				c, err := start("oom-"+strings.ReplaceAll(name, " ", ""), alpineImage, 0, small, "sh", "-c", tc.script)
				if err != nil {
					t.Fatal(err)
				}
				if tc.exited {
					if err := r.WaitUp(ctx, c.ID, 20*time.Second); err == nil {
						t.Fatal("it stayed up")
					}
				}
				// Long enough for Docker to have restarted it: the state has forgotten.
				time.Sleep(1500 * time.Millisecond)
				if p, log := look(c); p.Exited != tc.exited || (!p.OutOfMemory && (!p.Exited || p.Code != KilledCode)) { // see KilledCode
					t.Errorf("%+v, output %q", p, log)
				}
			})
		}
	})
	t.Run("another port", func(t *testing.T) {
		c, err := start("port", nginxImage, 3000, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.WaitHealthy(ctx, c.Addr, "", Visitor{}, 3*time.Second); err == nil || strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("health: %v", err)
		}
		if p, log := look(c); p.Exited || !slices.Equal(p.Listening, []Listener{{Port: 8080}}) || log == "" {
			t.Errorf("%+v, output %q", p, log)
		}
	})
	t.Run("only on localhost", func(t *testing.T) {
		c, err := start("local", alpineImage, 3000, nil, "nc", "-lk", "-s", "127.0.0.1", "-p", "3000", "-e", "cat")
		if err != nil {
			t.Fatal(err)
		}
		_ = r.WaitHealthy(ctx, c.Addr, "", Visitor{}, 2*time.Second)
		if p, _ := look(c); p.Exited || !slices.Equal(p.Listening, []Listener{{Port: 3000, Local: true}}) {
			t.Errorf("%+v", p)
		}
	})
	t.Run("listens on nothing", func(t *testing.T) {
		c, err := start("none", alpineImage, 3000, nil, "sleep", "60")
		if err != nil {
			t.Fatal(err)
		}
		if p, log := look(c); p.Exited || p.Listening == nil || len(p.Listening) != 0 || log != "" {
			t.Errorf("%+v, output %q", p, log)
		}
	})
	t.Run("answers badly", func(t *testing.T) {
		c, err := start("bad", nginxImage, 8080, nil)
		if err != nil {
			t.Fatal(err)
		}
		err = r.WaitHealthy(ctx, c.Addr, "/missing", Visitor{}, 3*time.Second)
		if e, ok := errors.AsType[*UnhealthyError](err); !ok || e.Status != 404 {
			t.Errorf("health: %v", err)
		}
	})
}
