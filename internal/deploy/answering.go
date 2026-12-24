package deploy

import (
	"context"
	"slices"
	"strings"
	"sync"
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
		if x, err = d.Store.GetDeploy(id); err != nil || d.unrouted(x) || slices.ContainsFunc(d.hosts(s, x), d.Router.Asleep) {
			return false
		}
	}
	_, err = d.answering(ctx, s, x)
	return err == nil
}
