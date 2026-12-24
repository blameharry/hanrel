package deploy

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

// exitsRetry is how long after Docker ended its stream of events, as when it
// restarts, hanrel asks for it again.
const exitsRetry = 5 * time.Second

// sameExit is how long hanrel's own log says nothing more of an app that keeps
// ending for the same reason.
const sameExit = time.Hour

// DatabaseEnded says how a database with so much memory ended.
func DatabaseEnded(memoryMB int64, x runtime.Exits) string {
	code := x.Code
	if x.Killed > 0 {
		code = runtime.KilledCode
	}
	why := ended(store.ServiceConfig{MemoryMB: memoryMB}, runtime.Postmortem{Exited: true, Code: code, OutOfMemory: x.OutOfMemory > 0})
	return strings.Replace(why, "the app", "the database", 1)
}

// RunExits records why live apps end by themselves, until WaitDrains is called.
// Docker starts them again within moments, so nothing else would say so.
// ponytail: what ends while hanrel does not run is not counted. Docker keeps
// its last 256 events; asking since hanrel last ran would find some of it.
func (d *Deployer) RunExits() {
	d.tracked(func(ctx context.Context) {
		logged := map[string]time.Time{} // by deploy and reason
		since := time.Now()
		for {
			var err error
			since, err = d.Runner.Exits(ctx, since, func(x runtime.Exits) { d.exited(x, logged) })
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

// exited records x if it was the container of a live deploy. Memory, certain or
// probable, is the reason if any of x was for it: what fails right after is
// often only the consequence.
func (d *Deployer) exited(x runtime.Exits, logged map[string]time.Time) {
	if x.Deploy == "" {
		if d.OtherExited != nil {
			d.OtherExited(x)
		}
		return
	}
	dep, err := d.Store.GetDeploy(x.Deploy)
	if err != nil {
		return // of another hanrel on this Docker, or deleted
	}
	code := x.Code
	if x.Killed > 0 {
		code = runtime.KilledCode
	}
	why := ended(dep.Config, runtime.Postmortem{Exited: true, Code: code, OutOfMemory: x.OutOfMemory > 0})
	ok, err := d.Store.RecordRestarts(dep.ID, x.ID, store.Restarts{Count: x.Count, OutOfMemory: x.OutOfMemory, Killed: x.Killed, At: x.At, Reason: why})
	if err != nil {
		slog.Error("record the restart of an app", "deploy", dep.ID, "err", err)
		return
	}
	for k, at := range logged {
		if x.At.Sub(at) >= sameExit {
			delete(logged, k)
		}
	}
	if _, said := logged[dep.ID+why]; ok && !said {
		logged[dep.ID+why] = x.At
		slog.Warn("a live app ended by itself; Docker starts it again", "deploy", dep.ID, "why", why, "times", x.Count)
	}
}
