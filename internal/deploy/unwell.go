package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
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
	kind   int       // of the failure: the status of the answer, 0 for none, or kindExited
}

const kindExited = -1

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
	delete(d.down, id)
	d.mu.Unlock()
}

// Trouble returns why live deploy id does not serve, or is served without passing its
// health check, as far as is known: nil if nothing is. That it is down is kept
// in memory only too, and for every kind of service.
func (d *Deployer) Trouble(id string) *Unwell {
	d.mu.Lock()
	u, ok := d.down[id]
	d.mu.Unlock()
	if ok {
		return &u
	}
	return d.Unwell(id)
}

// setDown records why x, which is down, could not be started again.
func (d *Deployer) setDown(id, why string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.down == nil {
		d.down = map[string]Unwell{}
	}
	d.down[id] = Unwell{At: time.Now(), Reason: why}
}

// stayedUp forgets that x was down once it has been up for long enough, however
// it came up. One with a host is asked for its health sooner (dropOldOutput);
// the check of the others fails once their container was restarted.
func (d *Deployer) stayedUp(x store.Deploy, now time.Time) {
	d.mu.Lock()
	u, down := d.down[x.ID]
	d.mu.Unlock()
	if !down {
		return
	}
	if d.repairs.Tried(x.ID) {
		s, err := d.slotOf(x)
		if err != nil || store.Public(s.svc.Type) || now.Sub(u.At) < 2*ReconcileEvery || (x.Restarts != nil && x.Restarts.At.After(u.At)) {
			return
		}
	}
	d.notDown(x.ID)
}

func (d *Deployer) notDown(id string) {
	d.mu.Lock()
	delete(d.down, id)
	d.mu.Unlock()
}

// Resting returns the Nap state of live deploy id: "" if it is meant to answer.
func (d *Deployer) Resting(id string) string {
	x, err := d.Store.GetDeploy(id)
	if err != nil {
		return ""
	}
	s, err := d.slotOf(x)
	if err != nil {
		return ""
	}
	return d.Nap(s.p, s.svc, x)
}

// notWell records why x's container c did not pass its health check within wait.
// The reason of an earlier failure of the same kind, found with more time, stays.
// It records nothing if ctx ends.
func (d *Deployer) notWell(ctx context.Context, s slot, x store.Deploy, c runtime.Container, wait time.Duration, vals [][]byte, cause error) {
	u := Unwell{At: time.Now()}
	var p runtime.Postmortem
	if answer, ok := errors.AsType[*runtime.UnhealthyError](cause); ok {
		u.kind = answer.Status
	} else {
		p, _ = d.Runner.Postmortem(ctx, c.ID, 0, io.Discard) // what it could not find out it says in p
		// Docker counts an end of long ago too, and cause can be of that one. It
		// has an app that crashes now running again within moments, so that it
		// runs says nothing, only for how long.
		if p.Up > healthTimeout {
			p.Exited, p.OutOfMemory = false, false
		}
		if p.Exited {
			u.kind = kindExited
		}
	}
	if was := d.Unwell(x.ID); was != nil && was.kind == u.kind {
		u.Reason = was.Reason
	} else {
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

// moved says that hanrel's own host for x is not the one it had when it was
// deployed, "" if it is, or if x goes by a custom domain: the health check asks
// hanrel's host whatever that is.
func (d *Deployer) moved(s slot, x store.Deploy) string {
	sealed, ok := x.Env[store.EnvSelfURL]
	hosts := d.hosts(s, x)
	if !ok || !slices.Contains(x.PlainEnv, store.EnvSelfURL) || len(hosts) == 0 {
		return ""
	}
	was, err := secrets.Open(d.Key, sealed)
	if err != nil {
		return ""
	}
	u, err := url.Parse(string(was))
	if err != nil {
		return ""
	}
	// The label stays what it is, only the domain after it changes.
	label, _, _ := strings.Cut(hosts[0], ".")
	if before, _, _ := strings.Cut(u.Hostname(), "."); before != label || u.Hostname() == hosts[0] {
		return ""
	}
	environment := store.EnvProduction
	if s.pv.ID != "" {
		environment = store.EnvPreview
	}
	if file, err := d.Store.BlueprintEnv(s.svc.ID, environment); err != nil || file[store.EnvSelfURL] != nil {
		return "" // hanrel.yaml's own value
	}
	if custom, err := d.Store.ListDomains(s.p.ID); err != nil || slices.ContainsFunc(custom, func(c store.Domain) bool { return c.Host == u.Hostname() }) {
		return ""
	}
	return fmt.Sprintf("hanrel's host for it changed from %s to %s since this deploy, so deploying it again may be enough", u.Hostname(), hosts[0])
}
