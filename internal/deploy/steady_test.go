package deploy

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/store"
)

func TestSteady(t *testing.T) {
	w := Window{Every: 25 * time.Millisecond, For: 400 * time.Millisecond, Most: 1200 * time.Millisecond}
	part := func(n int) time.Duration { return w.For * time.Duration(n) / 10 } // tenths of For
	always := func(time.Duration) bool { return true }
	for _, tc := range []struct {
		name     string
		answers  func(at time.Duration) bool // the app, that long after the look began
		restarts []time.Duration             // of its container
		unrouted bool
		gone     bool          // its container
		trouble  time.Duration // for so long Docker says and starts nothing
		up       bool
		least    time.Duration // how long it has to look
	}{
		{name: "well", answers: always, up: true, least: w.For},
		{name: "never answers", answers: func(time.Duration) bool { return false }, least: w.Most},
		{name: "answers once and dies", answers: func(at time.Duration) bool { return at < part(1) }, least: w.Most},
		{name: "dies after a third", answers: func(at time.Duration) bool { return at < part(3) }, least: w.Most},
		{name: "a hiccup in the middle", answers: func(at time.Duration) bool { return at < part(3) || at > part(5) }, up: true, least: w.For},
		{name: "a hiccup at the end", answers: func(at time.Duration) bool { return at < part(9) || at > part(12) }, up: true, least: part(12)},
		{name: "slow to come", answers: func(at time.Duration) bool { return at > part(15) }, up: true, least: part(15)},
		{name: "started again once", answers: always, restarts: []time.Duration{part(5)}, up: true, least: part(14)},
		{name: "started again and again", answers: always, restarts: []time.Duration{part(3), part(9), part(15), part(21), part(27)}, least: w.Most},
		{name: "has no route", answers: always, unrouted: true, up: true, least: w.For},
		{name: "has no route and does not answer", answers: func(time.Duration) bool { return false }, unrouted: true, least: w.Most},
		{name: "its container is gone", answers: always, gone: true, up: true, least: w.For},
		{name: "has no route, and Docker is in trouble", answers: always, unrouted: true, trouble: part(20), up: true, least: part(20)},
		{name: "its container is gone, and Docker is in trouble", answers: always, gone: true, trouble: part(22), up: true, least: w.Most}, // a new container late: it gets its time
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := setup(t)
			dep := deployOK(t, e)
			if tc.unrouted {
				e.d.Router.SetDown(e.host)
			}
			if tc.gone {
				e.r.Kill(status(t, e, dep.ID).ContainerID)
			}
			if tc.trouble > 0 {
				e.r.SetInspectErr(errors.New("docker: i/o timeout"))
				e.r.SetStopErr(errors.New("docker: i/o timeout"))
				defer time.AfterFunc(tc.trouble, func() { e.r.SetInspectErr(nil); e.r.SetStopErr(nil) }).Stop()
			}
			begun := time.Now()
			e.r.SetHealth(func(context.Context, string) error {
				if tc.answers(time.Since(begun)) {
					return nil
				}
				return errors.New("no")
			})
			for _, at := range tc.restarts {
				defer time.AfterFunc(at, func() {
					_, _ = e.d.Store.RecordRestarts(dep.ID, dep.ContainerID, store.Restarts{Count: 1, At: time.Now(), Reason: "test"})
				}).Stop()
			}
			apps, err := e.d.AwakeApps()
			if err != nil || len(apps) != 1 {
				t.Fatalf("%+v, %v", apps, err)
			}
			up, down := e.d.Steady(context.Background(), apps, w)
			if (len(up) == 1) != tc.up || len(up)+len(down) != 1 {
				t.Errorf("up %v, down %v, want up %v", up, down, tc.up)
			}
			if took := time.Since(begun); took < tc.least {
				t.Errorf("judged after %v, want at least %v", took, tc.least)
			}
		})
	}
}

// A sick app beside one that is up does not lengthen the look.
func TestSteadyEndsWithOneUp(t *testing.T) {
	e := setup(t)
	deployOK(t, e)
	e.apps(t, "sick", 1)
	e.sick(t)
	apps, err := e.d.AwakeApps()
	if err != nil {
		t.Fatal(err)
	}
	begun := time.Now()
	up, down := e.d.Steady(context.Background(), apps, Window{Every: 10 * time.Millisecond, For: 100 * time.Millisecond, Most: time.Hour})
	if len(up) != 1 || up[0].Name != "app" || len(down) != 1 || down[0].Name != "sick0" {
		t.Errorf("up %v, down %v", up, down)
	}
	if took := time.Since(begun); took > 30*time.Second {
		t.Errorf("took %v", took)
	}
}
