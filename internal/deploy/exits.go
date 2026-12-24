package deploy

import (
	"context"
	"log/slog"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
)

// exitsRetry is how long after Docker ended its stream of events, as when it
// restarts, hanrel asks for it again.
const exitsRetry = 5 * time.Second

// RunExits records why live apps end by themselves, until WaitDrains is called.
// Docker starts them again within moments, so nothing else would say so.
// ponytail: what ends while hanrel does not run is not counted. Docker keeps
// its last 256 events; asking since hanrel last ran would find some of it.
func (d *Deployer) RunExits() {
	d.tracked(func(ctx context.Context) {
		since := time.Now()
		for {
			// One that is told twice, after a stream that broke, counts once.
			err := d.Runner.Exits(ctx, since, func(x runtime.Exit) { since = x.At; d.exited(x) })
			if ctx.Err() != nil {
				return
			}
			slog.Warn("restarts of apps are not seen for a moment", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(exitsRetry):
			}
		}
	})
}

// exited records x if it was the container of a live deploy.
func (d *Deployer) exited(x runtime.Exit) {
	dep, err := d.Store.GetDeploy(x.Deploy)
	if err != nil {
		return // of another hanrel on this Docker, or deleted
	}
	why := ended(dep.Config, runtime.Postmortem{Exited: true, Code: x.Code, OutOfMemory: x.OutOfMemory})
	ok, err := d.Store.RecordRestart(dep.ID, x.ID, why, x.At)
	if err != nil {
		slog.Error("record the restart of an app", "deploy", dep.ID, "err", err)
	} else if ok {
		slog.Warn("a live app ended by itself; Docker starts it again", "deploy", dep.ID, "why", why)
	}
}
