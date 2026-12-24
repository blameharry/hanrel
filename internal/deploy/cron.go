package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/blameharry/hanrel/internal/cron"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

const (
	keepRuns          = 100 // per service in production, and again in all its previews, with their logs
	defaultRunTimeout = time.Hour
	maxRunLog         = 10 << 20 // bytes of one run's output that are kept
	maxJobs           = 5        // production cron runs at a time on the box; the rest wait their turn
	maxPreviewJobs    = 2        // the same for previews, apart, so branches never hold up production's
)

// Refusals of PrepareRun.
var (
	ErrNotCron        = errors.New("only a cron service has runs")
	ErrNotDeployed    = errors.New("the service has no live deploy to run")
	ErrAlreadyRunning = errors.New("the previous run is still going")
)

var errCancelled = errors.New("cancelled: the service or its preview was removed, or hanrel is shutting down")

// takeJobSlot waits for one of the maxJobs places, or for a preview one of
// the maxPreviewJobs, so everything due on the hour does not start at once.
// free gives the place back; ok is false if ctx ends first.
func (d *Deployer) takeJobSlot(ctx context.Context, preview bool) (free func(), ok bool) {
	d.mu.Lock()
	if d.jobSlots == nil {
		d.jobSlots = map[bool]chan struct{}{false: make(chan struct{}, maxJobs), true: make(chan struct{}, maxPreviewJobs)}
	}
	slots := d.jobSlots[preview]
	d.mu.Unlock()
	select {
	case slots <- struct{}{}:
		return func() { <-slots }, true
	case <-ctx.Done():
		return nil, false
	}
}

// job is a cron run in progress, keyed by its slot (slot.lockKey): a service
// never has two in production, or in one preview.
type job struct {
	ctx    context.Context // cancelled by stopRun
	cancel context.CancelFunc
	done   chan struct{}
}

// RunLogPath is <dataDir>/logs/<runID>.run.log.
func RunLogPath(dataDir, runID string) string {
	return filepath.Join(dataDir, "logs", runID+".run.log")
}

func runContainer(p store.Project, r store.Run) string { return "hanrel-" + p.Name + "-" + r.ID }

// PrepareRun records a run of a cron service's live deploy without starting
// it. The caller must pass it to ExecuteRun or AbandonRun: until then the
// service cannot run again.
func (d *Deployer) PrepareRun(svc store.Service, trigger string) (store.Run, error) {
	if svc.Type != store.TypeCron {
		return store.Run{}, ErrNotCron
	}
	dep, err := d.Store.LiveDeploy(svc.ID)
	if errors.Is(err, store.ErrNotFound) {
		return store.Run{}, ErrNotDeployed
	}
	if err != nil {
		return store.Run{}, err
	}
	return d.prepareRun(dep, trigger)
}

// runKey is slot.lockKey from the IDs alone.
func runKey(serviceID, previewID string) string { return serviceID + "/" + previewID }

func (d *Deployer) prepareRun(dep store.Deploy, trigger string) (store.Run, error) {
	key := runKey(dep.ServiceID, dep.PreviewID)
	j := &job{done: make(chan struct{})}
	j.ctx, j.cancel = context.WithCancel(context.Background())
	d.mu.Lock()
	if d.jobs[key] != nil {
		d.mu.Unlock()
		j.cancel()
		return store.Run{}, ErrAlreadyRunning
	}
	if d.jobs == nil {
		d.jobs = map[string]*job{}
	}
	d.jobs[key] = j
	d.mu.Unlock()
	// Read after the slot is taken: a teardown retires the deploy first and
	// then stops the slot's run, so it either stops this one or this sees it.
	if now, err := d.Store.GetDeploy(dep.ID); err != nil || now.Status != "live" {
		d.endRun(key)
		return store.Run{}, errors.Join(ErrNotDeployed, err)
	}
	run, err := d.Store.CreateRun(dep, trigger)
	if err != nil {
		d.endRun(key)
		return store.Run{}, err
	}
	if err := createLog(RunLogPath(d.DataDir, run.ID)); err != nil {
		d.AbandonRun(run, "run log: "+err.Error())
		return store.Run{}, err
	}
	return run, nil
}

// endRun frees the slot of key for its next run.
func (d *Deployer) endRun(key string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if j := d.jobs[key]; j != nil {
		delete(d.jobs, key)
		j.cancel()
		close(j.done)
	}
}

// AbandonRun records a prepared run that never started as failed.
func (d *Deployer) AbandonRun(run store.Run, why string) {
	defer d.endRun(runKey(run.ServiceID, run.PreviewID))
	run.Status, run.Error = store.RunFailed, why
	d.finishRun(run)
}

func (d *Deployer) finishRun(run store.Run) store.Run {
	done, err := d.Store.FinishRun(run)
	if err != nil && !errors.Is(err, store.ErrNotFound) { // not found: its service was deleted meanwhile
		slog.Error("record cron run", "run", run.ID, "err", err)
	}
	return done
}

// ExecuteRun runs a prepared run to its end in a fresh container of the
// deploy it names, with its output redacted into the run's log. A non zero
// exit, a timeout, ctx ending and the service's deletion all record it failed.
// It first waits for a place (takeJobSlot); its timeout starts after.
func (d *Deployer) ExecuteRun(ctx context.Context, run store.Run) store.Run {
	defer d.endRun(runKey(run.ServiceID, run.PreviewID))
	d.mu.Lock()
	j := d.jobs[runKey(run.ServiceID, run.PreviewID)]
	d.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(j.ctx, cancel)()
	if run.PreviewID != "" {
		var release func()
		ctx, release = d.Writes(ctx, true)
		defer release()
	}

	exit, ran, err := 0, false, errCancelled
	if free, ok := d.takeJobSlot(ctx, run.PreviewID != ""); ok {
		exit, ran, err = d.runJob(ctx, run)
		free()
	}
	if err != nil && CutOff(ctx) {
		err = ErrDiskLow
	}
	run.Status = store.RunSucceeded
	if ran {
		run.ExitCode = &exit
	}
	switch {
	case err != nil:
		run.Status, run.Error = store.RunFailed, err.Error()
	case exit != 0:
		run.Status, run.Error = store.RunFailed, fmt.Sprintf("exit code %d", exit)
		switch exit {
		case 126:
			run.Error += ": the command could not be run"
		case 127:
			run.Error += ": command not found"
		}
	}
	run = d.finishRun(run)
	environment := store.EnvProduction
	if run.PreviewID != "" {
		environment = store.EnvPreview
	}
	d.pruneRuns(run.ServiceID, environment)
	return run
}

// runJob returns the job's exit code, whether it has one, and a redacted error.
func (d *Deployer) runJob(ctx context.Context, run store.Run) (exit int, ran bool, err error) {
	dep, err := d.Store.GetDeploy(run.DeployID)
	if err != nil {
		return 0, false, err
	}
	s, err := d.slotOf(dep)
	if err != nil {
		return 0, false, err
	}
	vals, err := d.SecretValues(dep)
	if err != nil {
		return 0, false, err
	}
	f, err := os.OpenFile(RunLogPath(d.DataDir, run.ID), os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // path is DataDir plus a store generated run ID
	if err != nil {
		return 0, false, err
	}
	w := secrets.Redactor(&cappedWriter{w: f, left: maxRunLog}, vals)
	timeout := time.Duration(dep.Config.TimeoutSeconds) * time.Second
	if timeout == 0 {
		timeout = defaultRunTimeout
	}
	jctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	spec, err := d.spec(jctx, s, dep)
	if err == nil {
		d.wakeCompanions(jctx, s.group())
		spec.Name = runContainer(s.p, run)
		spec.Labels["hanrel.run"] = run.ID
		exit, err = d.Runner.RunJob(jctx, spec, w)
	}
	cerr := errors.Join(w.Close(), f.Close())
	switch {
	case ctx.Err() != nil:
		return 0, false, errCancelled
	case jctx.Err() != nil:
		return 0, false, fmt.Errorf("timed out after %v", timeout)
	case err != nil:
		return 0, false, errors.New(redact(loopbackRe.ReplaceAllString(err.Error(), "the container"), vals))
	case cerr != nil:
		return exit, true, fmt.Errorf("run log: %w", cerr)
	}
	return exit, true, nil
}

// pruneRuns drops the runs of a service beyond the newest keepRuns, with
// their logs, in production or in its previews: neither pushes out the other's.
func (d *Deployer) pruneRuns(serviceID, environment string) {
	runs, err := d.Store.ListRuns(serviceID, environment, -1)
	if err != nil {
		slog.Warn("prune cron runs", "service", serviceID, "err", err)
		return
	}
	for _, r := range runs[min(len(runs), keepRuns):] {
		if r.Status == store.RunRunning {
			continue
		}
		d.removeRunLog(r.ID)
		if err := d.Store.DeleteRun(r.ID); err != nil {
			slog.Warn("prune cron run", "run", r.ID, "err", err)
		}
	}
}

func (d *Deployer) removeRunLog(runID string) {
	if err := os.Remove(RunLogPath(d.DataDir, runID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("remove cron run log", "run", runID, "err", err)
	}
}

// stopRun cancels the run of slot key, if it has one, and waits for its end.
func (d *Deployer) stopRun(key string) {
	d.mu.Lock()
	j := d.jobs[key]
	d.mu.Unlock()
	if j != nil {
		j.cancel()
		<-j.done
	}
}

// failInterruptedRuns records the runs a restart cut off as failed and returns
// them, for stopInterruptedRun.
// ponytail: a run does not survive a hanrel restart; adopting the running
// container would, if long jobs and upgrades ever collide in practice.
// From here on their services count as running, so that nobody starts another run
// beside a container that is still there, on the same disk: see endInterruptedRuns.
func (d *Deployer) failInterruptedRuns() ([]store.Run, error) {
	runs, err := d.Store.RunningRuns()
	if err != nil {
		return nil, err
	}
	for _, r := range runs {
		r.Status, r.Error = store.RunFailed, "interrupted by restart"
		d.finishRun(r)
		j := &job{done: make(chan struct{})}
		j.ctx, j.cancel = context.WithCancel(context.Background())
		d.mu.Lock()
		if d.jobs == nil {
			d.jobs = map[string]*job{}
		}
		if key := runKey(r.ServiceID, r.PreviewID); d.jobs[key] == nil {
			d.jobs[key] = j
		}
		d.mu.Unlock()
	}
	return runs, nil
}

// endInterruptedRuns stops the containers of runs, at once, and frees each service
// for its next run once its own are gone. One that cannot be stopped is freed
// too: Docker's own look at the disk is then all that is left (runtime.volumeFree).
func (d *Deployer) endInterruptedRuns(ctx context.Context, runs []store.Run) error {
	bySlot := map[string][]store.Run{}
	for _, r := range runs {
		key := runKey(r.ServiceID, r.PreviewID)
		bySlot[key] = append(bySlot[key], r)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	for key, rs := range bySlot {
		wg.Go(func() {
			defer d.endRun(key)
			for _, r := range rs {
				if err := d.stopInterruptedRun(ctx, r); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (d *Deployer) stopInterruptedRun(ctx context.Context, r store.Run) error {
	p, err := d.Store.ProjectByID(r.ProjectID)
	if err == nil {
		err = d.Runner.Stop(ctx, runContainer(p, r))
	}
	if err != nil {
		return fmt.Errorf("stop interrupted run %s: %w", r.ID, err)
	}
	return nil
}

// RunCron starts every due cron service each minute until ctx ends, then
// waits for the runs it started (ctx ending stops them). Minutes missed while
// hanrel was down or the box asleep are not made up. Call it after Restore.
func (d *Deployer) RunCron(ctx context.Context) {
	next := time.Now().Truncate(time.Minute).Add(time.Minute)
	for {
		select {
		case <-ctx.Done():
			d.cronRuns.Wait()
			return
		case <-time.After(time.Until(next)):
		}
		d.cronTick(ctx, next)
		next = next.Add(time.Minute)
		if now := time.Now().Truncate(time.Minute); next.Before(now) {
			next = now
		}
	}
}

// cronTick starts the cron services due in at's minute. The schedule is the
// live deploy's, like everything else about how it runs.
func (d *Deployer) cronTick(ctx context.Context, at time.Time) {
	deps, err := d.Store.LiveCronDeploys()
	if err != nil {
		slog.Error("cron", "err", err)
		return
	}
	for _, dep := range deps {
		sched, err := cron.Parse(dep.Config.Schedule)
		if err != nil || !sched.Matches(at) {
			continue // a stored schedule was validated; it cannot fail to parse
		}
		run, err := d.prepareRun(dep, "schedule")
		if err != nil {
			slog.Warn("cron run skipped", "service", dep.ServiceID, "deploy", dep.ID, "err", err)
			continue
		}
		d.cronRuns.Go(func() { d.ExecuteRun(ctx, run) })
	}
}

// cappedWriter passes the first left bytes to w and drops the rest after one
// notice. It never fails for being full, so the job keeps running.
type cappedWriter struct {
	w    io.Writer
	left int
	cut  bool
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	k := min(len(p), c.left)
	if _, err := c.w.Write(p[:k]); err != nil {
		return 0, err
	}
	c.left -= k
	if k < len(p) && !c.cut {
		c.cut = true
		if _, err := io.WriteString(c.w, "\nhanrel: log truncated\n"); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}
