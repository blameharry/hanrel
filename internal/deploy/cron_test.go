package deploy

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

func (e env) cron(t *testing.T, c store.ServiceConfig) store.Service {
	t.Helper()
	if c.Schedule == "" {
		c.Schedule = "0 6 * * *"
	}
	svc := e.typed(t, "digest", store.TypeCron, c)
	e.deployService(t, svc)
	return svc
}

func (e env) runs(t *testing.T, svc store.Service) []store.Run {
	t.Helper()
	rs, err := e.d.Store.ListRuns(svc.ID, "", -1)
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// A cron deploy starts nothing; the schedule of the live deploy does.
func TestCronSchedule(t *testing.T) {
	e := setup(t)
	e.setEnv(t, "OTHER", "web-only")
	svc := e.typed(t, "digest", store.TypeCron, store.ServiceConfig{Schedule: "0 6 * * *", Command: []string{"node", "digest.js"}, MemoryMB: 128, DiskPath: "/data"})
	dep := e.deployService(t, svc)
	if len(e.r.Specs()) != 0 || dep.Status != "live" || e.d.Router.Has("app-digest.example.test") {
		t.Fatalf("deploying a cron service started %d containers", len(e.r.Specs()))
	}
	six := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	e.d.cronTick(context.Background(), six.Add(time.Minute))
	e.d.cronTick(context.Background(), six)
	e.d.cronRuns.Wait()
	jobs := e.r.Jobs()
	if len(jobs) != 1 {
		t.Fatalf("%d runs, want 1", len(jobs))
	}
	j := jobs[0]
	if j.Image != dep.Image || j.Network != "hanrel-app" || j.Port != 0 || len(j.Aliases) != 0 || j.Entrypoint[1] != "digest.js" || j.Limits.MemoryBytes != 128<<20 || j.Env["OTHER"] != "" || j.Volume.Path != "/data" {
		t.Fatalf("job spec = %+v", j)
	}
	rs := e.runs(t, svc)
	if len(rs) != 1 || rs[0].Status != store.RunSucceeded || rs[0].ExitCode == nil || *rs[0].ExitCode != 0 || rs[0].Trigger != "schedule" || rs[0].DeployID != dep.ID || rs[0].FinishedAt == nil {
		t.Fatalf("runs = %+v", rs)
	}
	// A schedule change applies at the next deploy.
	svc.Config.Schedule = "0 7 * * *"
	if err := e.d.Store.SetServiceConfig(svc, svc.Config); err != nil {
		t.Fatal(err)
	}
	e.d.cronTick(context.Background(), six.Add(time.Hour))
	e.d.cronRuns.Wait()
	if len(e.r.Jobs()) != 1 {
		t.Fatal("an undeployed schedule fired")
	}
}

func TestCronRunFailsAndRedacts(t *testing.T) {
	e := setup(t)
	svc := e.typed(t, "digest", store.TypeCron, store.ServiceConfig{Schedule: "* * * * *"})
	sealed := sealFor(t, e, "s3cret-value")
	if err := e.d.Store.SetEnv(svc.ID, store.EnvProduction, "TOKEN", sealed); err != nil {
		t.Fatal(err)
	}
	e.deployService(t, svc)
	e.r.JobExit = 3
	run, err := e.d.PrepareRun(svc, "manual")
	if err != nil {
		t.Fatal(err)
	}
	run = e.d.ExecuteRun(context.Background(), run)
	if run.Status != store.RunFailed || run.ExitCode == nil || *run.ExitCode != 3 || run.Error != "exit code 3" {
		t.Fatalf("run = %+v", run)
	}
	log, err := os.ReadFile(RunLogPath(e.dataDir, run.ID))
	if err != nil || strings.Contains(string(log), "s3cret-value") || !strings.Contains(string(log), "[redacted]") {
		t.Fatalf("log %q %v", log, err)
	}
	if fi, err := os.Stat(RunLogPath(e.dataDir, run.ID)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("log mode: %v %v", fi, err)
	}
}

// A run refused for the egress policy stores and logs only the plain
// sentence.
func TestCronRunPausedSaysNoMore(t *testing.T) {
	e := setup(t)
	svc := e.typed(t, "digest", store.TypeCron, store.ServiceConfig{Schedule: "* * * * *"})
	e.deployService(t, svc)
	e.d.Egress = func(context.Context) error { return errNoEgress }
	run, err := e.d.PrepareRun(svc, "manual")
	if err != nil {
		t.Fatal(err)
	}
	run = e.d.ExecuteRun(context.Background(), run)
	log, err := os.ReadFile(RunLogPath(e.dataDir, run.ID))
	if err != nil || run.Status != store.RunFailed || run.Error != ErrPaused.Error() || strings.Contains(string(log), "egress") {
		t.Fatalf("run = %+v, log %q %v", run, log, err)
	}
}

// A service never has two runs at once, and one that hangs is timed out.
func TestCronNoOverlapAndTimeout(t *testing.T) {
	e := setup(t)
	svc := e.cron(t, store.ServiceConfig{Schedule: "* * * * *", TimeoutSeconds: 1})
	e.r.JobBlock = make(chan struct{})
	e.d.cronTick(context.Background(), time.Now())
	waitUntil(t, "the run", func() bool { return len(e.r.Jobs()) == 1 })
	if _, err := e.d.PrepareRun(svc, "manual"); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second run: %v", err)
	}
	e.d.cronTick(context.Background(), time.Now())
	e.d.cronRuns.Wait()
	rs := e.runs(t, svc)
	if len(rs) != 1 || rs[0].Status != store.RunFailed || rs[0].ExitCode != nil || !strings.Contains(rs[0].Error, "timed out after 1s") {
		t.Fatalf("runs = %+v", rs)
	}
	if _, err := e.d.PrepareRun(svc, "manual"); err != nil {
		t.Fatalf("a run after the timeout: %v", err)
	}
}

func TestCronRefusals(t *testing.T) {
	e := setup(t)
	web, _ := e.d.Store.PrimaryService(e.p.ID)
	if _, err := e.d.PrepareRun(web, "manual"); !errors.Is(err, ErrNotCron) {
		t.Fatalf("web: %v", err)
	}
	svc := e.typed(t, "digest", store.TypeCron, store.ServiceConfig{Schedule: "* * * * *"})
	if _, err := e.d.PrepareRun(svc, "manual"); !errors.Is(err, ErrNotDeployed) {
		t.Fatalf("not deployed: %v", err)
	}
}

// Deleting the service, a shutdown and a crash all end its run.
func TestCronRunEnds(t *testing.T) {
	e := setup(t)
	svc := e.cron(t, store.ServiceConfig{})
	e.r.JobBlock = make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	run, err := e.d.PrepareRun(svc, "manual")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan store.Run, 1)
	go func() { done <- e.d.ExecuteRun(ctx, run) }()
	waitUntil(t, "the first run", func() bool { return len(e.r.Jobs()) == 1 })
	cancel()
	if r := <-done; r.Status != store.RunFailed || !strings.Contains(r.Error, "cancelled") {
		t.Fatalf("shutdown: %+v", r)
	}

	// A crash leaves the row running.
	dep, _ := e.d.Store.LiveDeploy(svc.ID)
	stale, err := e.d.Store.CreateRun(dep, "schedule")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r, _ := e.d.Store.GetRun(stale.ID); r.Status != store.RunFailed || r.Error != "interrupted by restart" {
		t.Fatalf("after a crash: %+v", r)
	}

	if run, err = e.d.PrepareRun(svc, "manual"); err != nil {
		t.Fatal(err)
	}
	go func() { done <- e.d.ExecuteRun(context.Background(), run) }()
	waitUntil(t, "the second run", func() bool { return len(e.r.Jobs()) == 2 })
	if err := e.d.DeleteService(context.Background(), svc, true); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the run outlived its service")
	}
	if _, err := os.Stat(RunLogPath(e.dataDir, run.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("run log left behind: %v", err)
	}
	if rs := e.runs(t, svc); len(rs) != 0 {
		t.Fatalf("runs left behind: %+v", rs)
	}
}

func TestCronRunRetention(t *testing.T) {
	e := setup(t)
	svc := e.cron(t, store.ServiceConfig{})
	var first store.Run
	for i := range keepRuns + 2 {
		run, err := e.d.PrepareRun(svc, "manual")
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = run
		}
		e.d.ExecuteRun(context.Background(), run)
	}
	if n := len(e.runs(t, svc)); n != keepRuns {
		t.Fatalf("%d runs kept, want %d", n, keepRuns)
	}
	if _, err := os.Stat(RunLogPath(e.dataDir, first.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oldest log kept: %v", err)
	}
}

func TestCappedWriter(t *testing.T) {
	var b strings.Builder
	w := &cappedWriter{w: &b, left: 5}
	for _, s := range []string{"abc", "defg", "hij"} {
		if n, err := w.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("write: %d %v", n, err)
		}
	}
	if b.String() != "abcde\nhanrel: log truncated\n" {
		t.Fatalf("got %q", b.String())
	}
}

// Everything due in one minute runs, a few at a time.
func TestCronRunsQueue(t *testing.T) {
	e := setup(t)
	for i := range maxJobs + 3 {
		e.deployService(t, e.typed(t, "job"+string(rune('a'+i)), store.TypeCron, store.ServiceConfig{Schedule: "* * * * *"}))
	}
	e.r.JobBlock = make(chan struct{})
	e.d.cronTick(context.Background(), time.Now())
	waitUntil(t, "the first runs", func() bool { return len(e.r.Jobs()) == maxJobs })
	time.Sleep(50 * time.Millisecond)
	if n := len(e.r.Jobs()); n != maxJobs {
		t.Fatalf("%d jobs run at once, want %d", n, maxJobs)
	}
	// A queued run ends with its service, without ever starting.
	var queued store.Service
	for _, svc := range func() []store.Service { s, _ := e.d.Store.ListServices(e.p.ID); return s }() {
		if svc.Type == store.TypeCron && !slices.ContainsFunc(e.r.Jobs(), func(s runtime.RunSpec) bool { return s.Labels["hanrel.service"] == svc.ID }) {
			queued = svc
		}
	}
	if err := e.d.DeleteService(context.Background(), queued, false); err != nil {
		t.Fatal(err)
	}
	close(e.r.JobBlock)
	e.d.cronRuns.Wait()
	if n := len(e.r.Jobs()); n != maxJobs+2 {
		t.Fatalf("%d jobs ran, want %d", n, maxJobs+2)
	}
}

// However many cron runs branches start, production's own always get a place.
func TestPreviewCronNeverBlocksProduction(t *testing.T) {
	e := setup(t)
	every := store.ServiceConfig{Schedule: "* * * * *", Previews: true}
	for i := range maxJobs + 1 {
		e.typed(t, "job"+string(rune('a'+i)), store.TypeCron, every)
	}
	e.previewStack(t, "feat", "a")
	e.previewStack(t, "other", "b")
	e.r.JobBlock = make(chan struct{})
	t.Cleanup(e.d.cronRuns.Wait)
	t.Cleanup(func() { close(e.r.JobBlock) })
	e.d.cronTick(context.Background(), time.Now())
	waitUntil(t, "the previews' runs", func() bool { return len(e.r.Jobs()) == maxPreviewJobs })
	time.Sleep(30 * time.Millisecond)
	if n := len(e.r.Jobs()); n != maxPreviewJobs {
		t.Fatalf("%d preview runs at once", n)
	}
	svc, err := e.d.Store.GetService(e.p.ID, "joba")
	if err != nil {
		t.Fatal(err)
	}
	e.deployService(t, svc)
	e.d.cronTick(context.Background(), time.Now())
	waitUntil(t, "production's run", func() bool {
		return slices.ContainsFunc(e.r.Jobs(), func(s runtime.RunSpec) bool { return s.Network == Network(e.p) })
	})
}

// Runs in previews never push production's history out, nor the reverse.
func TestRunRetentionPerEnvironment(t *testing.T) {
	e := setup(t)
	svc := e.cron(t, store.ServiceConfig{Previews: true})
	run := func(dep store.Deploy) store.Run {
		t.Helper()
		r, err := e.d.prepareRun(dep, "schedule")
		if err != nil {
			t.Fatal(err)
		}
		return e.d.ExecuteRun(context.Background(), r)
	}
	live, err := e.d.Store.LiveDeploy(svc.ID)
	if err != nil {
		t.Fatal(err)
	}
	prod := run(live)
	var pv store.Deploy
	for _, d := range e.previewStack(t, "feat", "a") {
		if d.ServiceID == svc.ID {
			pv = d
		}
	}
	for range keepRuns + 3 {
		run(pv)
	}
	for environment, want := range map[string]int{store.EnvProduction: 1, store.EnvPreview: keepRuns, "": keepRuns + 1} {
		if rs, err := e.d.Store.ListRuns(svc.ID, environment, -1); err != nil || len(rs) != want {
			t.Fatalf("%q: %d runs, want %d (%v)", environment, len(rs), want, err)
		}
	}
	if _, err := os.Stat(RunLogPath(e.dataDir, prod.ID)); err != nil {
		t.Fatalf("production's log: %v", err)
	}
}
