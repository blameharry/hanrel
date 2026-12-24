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

// Exit is a deploy's container that ended although hanrel did not stop it.
// Docker starts it again, and then its state has forgotten this.
type Exit struct {
	ID, Deploy  string // the container, and its label hanrel.deploy
	Code        int
	OutOfMemory bool
	At          time.Time
}

// exitSettle is how long an exit waits for the oom event of the same moment:
// the daemon hears of the two apart and may tell them in either order.
const exitSettle = time.Second

// Exits calls each with every Exit since then, until ctx ends or the daemon
// ends the stream, which is always an error.
func (r *Runtime) Exits(ctx context.Context, since time.Time, each func(Exit)) error {
	ctx, cancel := context.WithCancel(ctx) // ends the stream
	defer cancel()
	ev := r.cli.Events(ctx, client.EventsListOptions{
		Since:   fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond()),
		Filters: client.Filters{}.Add("type", "container").Add("label", "hanrel.deploy").Add("event", "oom", "kill", "die"),
	})
	return exits(ctx, ev.Messages, ev.Err, exitSettle, each)
}

func exits(ctx context.Context, messages <-chan events.Message, errs <-chan error, settle time.Duration, each func(Exit)) error {
	oom := map[string]time.Time{}   // by container: when one of its processes was ended for memory
	killed := map[string]bool{}     // containers a signal was sent to: whoever did wanted them to end
	settling := map[string]Exit{}   // by container
	settled := make(chan string, 1) // containers whose exit has waited long enough
	for {
		select {
		case m := <-messages:
			id, at := m.Actor.ID, time.Unix(0, m.TimeNano)
			switch m.Action {
			case events.ActionKill:
				killed[id] = true
			case events.ActionOOM:
				if x, ok := settling[id]; ok {
					x.OutOfMemory = true
					settling[id] = x
				} else {
					oom[id] = at
				}
			case events.ActionDie:
				wanted, last := killed[id], oom[id]
				delete(killed, id)
				delete(oom, id)
				if wanted {
					continue
				}
				code, err := strconv.Atoi(m.Actor.Attributes["exitCode"])
				if err != nil {
					code = -1
				}
				// An older oom was of a child the app went on without.
				settling[id] = Exit{ID: id, Deploy: m.Actor.Attributes["hanrel.deploy"], Code: code, OutOfMemory: at.Sub(last) < 5*time.Second, At: at}
				time.AfterFunc(settle, func() {
					select {
					case settled <- id:
					case <-ctx.Done():
					}
				})
			}
		case id := <-settled:
			if x, ok := settling[id]; ok {
				delete(settling, id)
				each(x)
			}
		case err := <-errs:
			return errors.Join(errors.New("the stream of Docker's events ended"), err)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
