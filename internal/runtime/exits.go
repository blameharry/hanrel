package runtime

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"
)

// Exits are the ends of a container of hanrel's that it did not ask for, in
// quick succession: Docker starts it again a tenth of a second later at first,
// and its state then has forgotten the end before.
type Exits struct {
	ID, Deploy  string // the container, and its label hanrel.deploy, "" if it has none
	Name        string
	Count       int
	OutOfMemory int // how many of them were for memory
	Killed      int // how many more were killed, code KilledCode, and Docker did not say why
	Code        int // of the last one
	At          time.Time
}

// KilledCode is the exit code of a process ended by SIGKILL, which is how the
// kernel ends one at the memory limit. Docker does not always say so: containerd
// tells it of the memory and of the exit apart, and when the container's cgroup is
// gone first, the oom event never comes and State.OOMKilled stays false (1 of 200
// kills measured on Docker 28 with crun; none came late).
const KilledCode = 137

const (
	// exitSettle is how long after an exit it is told, unless another follows.
	// The daemon hears of an exit and of its oom apart, and may tell them in
	// either order. It is also what makes one call of a crash loop: Docker waits
	// twice as long each time, so that it soon is longer than this.
	exitSettle = time.Second
	// exitLookback is how far before the time asked for the stream starts, for
	// the signals of stops that go on then: longer than the longest StopGrace.
	exitLookback = 10 * time.Minute
)

// Exits calls each with all Exits after since, until ctx ends or the daemon ends
// the stream, which is always an error. It returns the time of the last event it
// has dealt with, to go on from.
func (r *Runtime) Exits(ctx context.Context, since time.Time, each func(Exits)) (time.Time, error) {
	ctx, cancel := context.WithCancel(ctx) // ends the stream
	defer cancel()
	from := since.Add(-exitLookback)
	ev := r.cli.Events(ctx, client.EventsListOptions{
		Since:   fmt.Sprintf("%d.%09d", from.Unix(), from.Nanosecond()),
		Filters: client.Filters{}.Add("type", "container").Add("label", "hanrel=1").Add("event", "start", "oom", "kill", "die"),
	})
	return exits(ctx, ev.Messages, ev.Err, since, each)
}

// life is what is known of a container that runs or has just ended.
type life struct {
	signalled bool      // whoever sent it wanted the container to end
	oom       time.Time // when one of its processes was ended for memory
	ended     bool
	lastOOM   bool  // the last of told was for memory
	told      Exits // still to be told
}

func exits(ctx context.Context, messages <-chan events.Message, errs <-chan error, since time.Time, each func(Exits)) (time.Time, error) {
	type due struct {
		id string
		at time.Time
	}
	lives := map[string]*life{}
	settled := make(chan due)
	tell := func(l *life) {
		if l.told.Count > 0 {
			each(l.told)
		}
		l.told, l.lastOOM = Exits{}, false
	}
	defer func() {
		for _, l := range lives { // the next stream goes on after them
			tell(l)
		}
	}()
	last := since
	for {
		select {
		case m := <-messages:
			id, at := m.Actor.ID, time.Unix(0, m.TimeNano)
			fresh := at.After(since)
			if at.After(last) {
				last = at
			}
			l := lives[id]
			if l == nil {
				l = &life{}
				lives[id] = l
			}
			switch m.Action {
			case events.ActionStart:
				l.signalled, l.ended, l.oom = false, false, time.Time{}
			case events.ActionKill:
				l.signalled = true
			case events.ActionOOM:
				// Of the end just before, if it is told late. 137 is a process
				// that was killed, as for memory: Docker may have the next one
				// running by then.
				if l.told.Count > 0 && !l.lastOOM && (l.ended || l.told.Code == KilledCode) {
					l.told.OutOfMemory++
					if l.told.Code == KilledCode {
						l.told.Killed--
					}
					l.lastOOM = true
				} else {
					l.oom = at
				}
			case events.ActionDie:
				wanted, oom := l.signalled, at.Sub(l.oom) < 5*time.Second // an older one was of a child it went on without
				l.signalled, l.ended, l.oom = false, true, time.Time{}
				if wanted || !fresh {
					if l.told.Count == 0 {
						delete(lives, id)
					}
					continue
				}
				code, err := strconv.Atoi(m.Actor.Attributes["exitCode"])
				if err != nil {
					code = -1
				}
				x := &l.told
				x.ID, x.Deploy, x.Code, x.At = id, m.Actor.Attributes["hanrel.deploy"], code, at
				x.Name = m.Actor.Attributes["name"]
				x.Count++
				l.lastOOM = oom
				switch {
				case oom:
					x.OutOfMemory++
				case code == KilledCode:
					x.Killed++
				}
				time.AfterFunc(exitSettle, func() {
					select {
					case settled <- due{id, at}:
					case <-ctx.Done():
					}
				})
			}
		case d := <-settled:
			if l := lives[d.id]; l != nil && l.told.At.Equal(d.at) { // else another followed
				tell(l)
				if l.ended {
					delete(lives, d.id)
				}
			}
		case err := <-errs:
			return last, errors.Join(errors.New("the stream of Docker's events ended"), err)
		case <-ctx.Done():
			return last, ctx.Err()
		}
	}
}
