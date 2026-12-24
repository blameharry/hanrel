package deploy

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"
)

// App is a live production app, for the question whether it answers.
type App struct {
	Deploy string `json:"deploy"`
	Name   string `json:"name"` // the project's, and the service's if it is not the primary one
}

// AwakeApps returns the live production apps with a host that do not sleep.
func (d *Deployer) AwakeApps() ([]App, error) {
	live, err := d.Store.ListLiveDeploys()
	if err != nil {
		return nil, err
	}
	var out []App
	for _, x := range live {
		if x.PreviewID != "" {
			continue
		}
		s, err := d.slotOf(x)
		if err != nil {
			continue // being deleted
		}
		if hosts := d.hosts(s, x); len(hosts) == 0 || slices.ContainsFunc(hosts, d.Router.Asleep) {
			continue
		}
		name := s.p.Name
		if !s.svc.Primary {
			name += "/" + s.svc.Name
		}
		out = append(out, App{Deploy: x.ID, Name: name})
	}
	slices.SortFunc(out, func(a, b App) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Answering splits apps by whether they pass their health check now. It wakes
// one that sleeps. One that is not live any more does not answer.
func (d *Deployer) Answering(ctx context.Context, apps []App) (yes, no []App) {
	ok := make([]bool, len(apps))
	var wg sync.WaitGroup
	for i, a := range apps {
		wg.Go(func() { ok[i] = d.answers(ctx, a.Deploy) })
	}
	wg.Wait()
	for i, a := range apps {
		if ok[i] {
			yes = append(yes, a)
		} else {
			no = append(no, a)
		}
	}
	return yes, no
}

// Window is how long Steady looks at apps.
type Window struct {
	Every time.Duration // between two asks
	For   time.Duration // how long at least
	Most  time.Duration // how long at most, while no app is up; see Steady
}

// steadyAsks in a row make an app steady.
const steadyAsks = 3

// Steady splits apps by whether they are up: they answer steadily at the end of w,
// and if their container was started again within it, for as long as w.For since.
// It is over after w.For if any app is up by then, and else goes on until one is,
// or for w.Most: an app that dies later than one look would see it is not up, and
// one that misses a moment is not down. An app without a route or a running
// container is repaired meanwhile, without waiting for reconcile, and gets the
// time to show for it, up to three times w.Most in all.
func (d *Deployer) Steady(ctx context.Context, apps []App, w Window) (up, down []App) {
	type look struct {
		container string
		restarts  int
		again     bool // started again within the window
		streak    int
		mending   chan bool // gets whether it answers after a try to repair it
		tried     time.Time // when the last try was over
		since     time.Time // when the first one was, or the last after which it answered
	}
	life := func(id string) (l look) {
		if x, err := d.Store.GetDeploy(id); err == nil {
			l.container = x.ContainerID
			if x.Restarts != nil {
				l.restarts = x.Restarts.Count
			}
		}
		return l
	}
	looks := make([]look, len(apps))
	for i, a := range apps {
		looks[i] = life(a.Deploy)
	}
	begun := time.Now()
	t := time.NewTicker(w.Every)
	defer t.Stop()
	for {
		yes, _ := d.Answering(ctx, apps)
		up, down = nil, nil
		for i, a := range apps {
			l := &looks[i]
			if now := life(a.Deploy); now.container != l.container || now.restarts != l.restarts {
				l.container, l.restarts, l.again, l.streak = now.container, now.restarts, true, 0
			}
			if l.mending != nil {
				select {
				case back := <-l.mending:
					l.mending, l.tried = nil, time.Now()
					if back || l.since.IsZero() {
						l.since = l.tried
					}
				default:
				}
			}
			if slices.Contains(yes, a) {
				l.streak++
			} else {
				l.streak = 0
				if l.mending == nil && time.Since(l.tried) >= 3*w.Every {
					l.mending = make(chan bool, 1)
					go func(c chan<- bool) { c <- d.mend(ctx, a.Deploy) }(l.mending)
				}
			}
			if l.streak >= steadyAsks && (!l.again || time.Duration(l.streak)*w.Every >= w.For) {
				up = append(up, a)
			} else {
				down = append(down, a)
			}
		}
		past := time.Since(begun)
		// Whether an app that needed a try to repair it still has it, or has not
		// had the time since to be steady, with a new container even.
		early := slices.ContainsFunc(looks, func(l look) bool {
			if l.since.IsZero() {
				return l.mending != nil
			}
			return time.Since(l.since) < w.For+steadyAsks*w.Every
		})
		if ctx.Err() != nil || (past >= w.For && len(up) > 0) || (past >= w.Most && (!early || w.Most <= w.For || past >= 3*w.Most)) {
			return up, down
		}
		select {
		case <-t.C:
		case <-ctx.Done():
			return up, down
		}
	}
}

// mend does for live deploy id what reconcile would at its next look, however
// often that failed before, and reports whether it answers then. It does nothing
// to one that is served and whose container is up.
func (d *Deployer) mend(ctx context.Context, id string) bool {
	if x, err := d.Store.GetDeploy(id); err == nil && x.Status == "live" && d.unrouted(x) {
		d.reroute(ctx, id, time.Now())
	}
	d.repairs.forget(id)
	d.repair(ctx, id, time.Now())
	return d.answers(ctx, id)
}

func (d *Deployer) answers(ctx context.Context, id string) bool {
	x, err := d.Store.GetDeploy(id)
	if err != nil || x.Status != "live" {
		return false
	}
	s, err := d.slotOf(x)
	if err != nil {
		return false
	}
	if slices.ContainsFunc(d.hosts(s, x), d.Router.Asleep) {
		d.waker(s.group())(ctx)
		if x, err = d.Store.GetDeploy(id); err != nil || slices.ContainsFunc(d.hosts(s, x), d.Router.Asleep) {
			return false
		}
	}
	if d.unrouted(x) { // whoever asks gets hanrel's own 503, whatever the app would say
		return false
	}
	_, err = d.answering(ctx, s, x)
	return err == nil
}
