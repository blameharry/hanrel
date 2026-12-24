package runtime

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/moby/api/types/events"
)

func TestExits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		messages, errs := make(chan events.Message), make(chan error, 1)
		var got []Exit
		done := make(chan error)
		go func() {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done <- exits(ctx, messages, errs, exitSettle, func(x Exit) { x.At = time.Time{}; got = append(got, x) })
		}()
		send := func(id string, a events.Action, code string) {
			messages <- events.Message{Action: a, TimeNano: time.Now().UnixNano(), Actor: events.Actor{ID: id, Attributes: map[string]string{"hanrel.deploy": "d_" + id, "exitCode": code}}}
		}
		expect := func(what string, want ...Exit) {
			t.Helper()
			time.Sleep(2 * exitSettle)
			synctest.Wait()
			if !slices.Equal(got, want) {
				t.Errorf("%s: got %+v, want %+v", what, got, want)
			}
			got = nil
		}

		send("a", events.ActionDie, "1")
		expect("a crash", Exit{ID: "a", Deploy: "d_a", Code: 1})
		send("a", events.ActionOOM, "")
		send("a", events.ActionDie, "137")
		expect("memory", Exit{ID: "a", Deploy: "d_a", Code: 137, OutOfMemory: true})
		send("a", events.ActionDie, "137")
		time.Sleep(time.Millisecond)
		send("b", events.ActionDie, "2")
		send("a", events.ActionOOM, "")
		expect("the oom event comes last", Exit{ID: "a", Deploy: "d_a", Code: 137, OutOfMemory: true}, Exit{ID: "b", Deploy: "d_b", Code: 2})
		send("a", events.ActionKill, "")
		send("a", events.ActionDie, "143")
		expect("stopped by hanrel")
		send("a", events.ActionDie, "3")
		expect("a crash after a stop", Exit{ID: "a", Deploy: "d_a", Code: 3})
		send("a", events.ActionOOM, "")
		time.Sleep(time.Minute)
		send("a", events.ActionDie, "1")
		expect("a child ran out of memory long before", Exit{ID: "a", Deploy: "d_a", Code: 1})

		gone := errors.New("gone")
		errs <- gone
		if err := <-done; !errors.Is(err, gone) {
			t.Errorf("the end of the stream: %v", err)
		}
	})
}
