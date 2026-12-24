package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

// Unwell is why a live app with a host did not pass its health check when hanrel last asked,
// which it does after a restart. It is served all the same, so nothing else says
// so. It is kept in memory only: the next start asks again.
type Unwell struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

// Unwell returns what is known against live deploy id, nil if nothing is.
func (d *Deployer) Unwell(id string) *Unwell {
	d.mu.Lock()
	defer d.mu.Unlock()
	if u, ok := d.unwell[id]; ok {
		return &u
	}
	return nil
}

// well forgets it.
func (d *Deployer) well(id string) {
	d.mu.Lock()
	delete(d.unwell, id)
	d.mu.Unlock()
}

// notWell records why x's container c did not pass its health check within wait.
// An earlier reason, found with more time, stays. It records nothing if ctx ends.
func (d *Deployer) notWell(ctx context.Context, s slot, x store.Deploy, c runtime.Container, wait time.Duration, vals [][]byte, cause error) {
	u := Unwell{At: time.Now()}
	if was := d.Unwell(x.ID); was != nil {
		u.Reason = was.Reason
	} else {
		var p runtime.Postmortem
		if _, answered := errors.AsType[*runtime.UnhealthyError](cause); !answered {
			p, _ = d.Runner.Postmortem(ctx, c.ID, 0, io.Discard) // what it could not find out it says in p
		}
		u.Reason = redact(loopbackRe.ReplaceAllString(explainFor(s.svc.Type, x.Config, p, cause, wait), "the container"), vals)
		if moved := d.moved(s, x); moved != "" {
			u.Reason = moved + "; " + u.Reason
		}
	}
	if ctx.Err() != nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.unwell == nil {
		d.unwell = map[string]Unwell{}
	}
	d.unwell[x.ID] = u
}

// moved says that the address hanrel gave x when it was deployed is not its
// address any more, "" if it is or hanrel gave it none.
func (d *Deployer) moved(s slot, x store.Deploy) string {
	sealed, ok := x.Env[store.EnvSelfURL]
	if !ok || !slices.Contains(x.PlainEnv, store.EnvSelfURL) {
		return ""
	}
	was, err := secrets.Open(d.Key, sealed)
	if err != nil {
		return ""
	}
	now, err := d.address(s, "url")
	if err != nil || now == string(was) {
		return ""
	}
	return fmt.Sprintf("its address changed from %s to %s since this deploy, so deploying it again may be enough", was, now)
}
