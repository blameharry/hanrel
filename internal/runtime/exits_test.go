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
		const ms = time.Millisecond
		start, kill, oom, die := events.ActionStart, events.ActionKill, events.ActionOOM, events.ActionDie
		type step struct {
			wait time.Duration
			a    events.Action
			code string
		}
		messages, errs := make(chan events.Message), make(chan error, 1)
		var got []Exits
		type end struct {
			last time.Time
			err  error
		}
		done := make(chan end)
		listen := func(since time.Time) {
			go func() {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				last, err := exits(ctx, messages, errs, since, func(x Exits) { x.At = time.Time{}; got = append(got, x) })
				done <- end{last, err}
			}()
		}
		send := func(id string, at time.Time, a events.Action, code string) {
			messages <- events.Message{Action: a, TimeNano: at.UnixNano(), Actor: events.Actor{ID: id, Attributes: map[string]string{"hanrel.deploy": "d_" + id, "exitCode": code}}}
		}
		expect := func(what string, want ...Exits) {
			t.Helper()
			time.Sleep(2 * exitSettle)
			synctest.Wait()
			if !slices.Equal(got, want) {
				t.Errorf("%s: got %+v, want %+v", what, got, want)
			}
			got = nil
		}
		opened := time.Now()
		listen(opened)
		time.Sleep(ms)
		one := func(count, oom, code int) Exits {
			return Exits{ID: "a", Deploy: "d_a", Count: count, OutOfMemory: oom, Code: code}
		}
		for _, tc := range []struct {
			what  string
			steps []step
			want  []Exits
		}{
			{"a crash", []step{{0, die, "1"}}, []Exits{one(1, 0, 1)}},
			{"memory", []step{{0, oom, ""}, {0, die, "137"}}, []Exits{one(1, 1, 137)}},
			{"the oom event comes last", []step{{0, die, "137"}, {ms, oom, ""}}, []Exits{one(1, 1, 137)}},
			{"the oom event comes after the restart", []step{{0, die, "137"}, {100 * ms, start, ""}, {ms, oom, ""}}, []Exits{one(1, 1, 137)}},
			{"Docker never tells of the memory", []step{{0, die, "137"}, {100 * ms, start, ""}, {50 * ms, die, "1"}}, []Exits{{ID: "a", Deploy: "d_a", Count: 2, Killed: 1, Code: 1}}},
			{"killed by hanrel", []step{{0, kill, ""}, {0, die, "137"}}, nil},
			{"stopped by hanrel", []step{{0, kill, ""}, {ms, die, "143"}}, nil},
			{"a crash after a stop", []step{{0, kill, ""}, {ms, die, "143"}, {ms, start, ""}, {ms, die, "3"}}, []Exits{one(1, 0, 3)}},
			{"a child ran out of memory long before", []step{{0, start, ""}, {ms, oom, ""}, {time.Minute, die, "1"}}, []Exits{one(1, 0, 1)}},
			// As the review of this found it: Docker's own count is 7.
			{"memory, then a crash loop", []step{
				{0, oom, ""}, {0, die, "137"}, {100 * ms, start, ""}, {50 * ms, die, "1"}, {200 * ms, start, ""}, {50 * ms, die, "1"},
				{400 * ms, start, ""}, {50 * ms, die, "1"}, {800 * ms, start, ""}, {50 * ms, die, "1"},
				{1600 * ms, start, ""}, {50 * ms, die, "1"}, {3200 * ms, start, ""}, {50 * ms, die, "1"},
			}, []Exits{one(5, 1, 1), one(1, 0, 1), one(1, 0, 1)}},
			{"memory each time", []step{{0, oom, ""}, {0, die, "137"}, {100 * ms, start, ""}, {ms, oom, ""}, {0, die, "137"}}, []Exits{one(2, 2, 137)}},
		} {
			for _, s := range tc.steps {
				time.Sleep(s.wait)
				send("a", time.Now(), s.a, s.code)
			}
			expect(tc.what, tc.want...)
		}
		send("a", time.Now(), die, "1")
		send("b", time.Now(), die, "2")
		time.Sleep(2 * exitSettle)
		synctest.Wait()
		if len(got) != 2 {
			t.Errorf("two containers at once: %+v", got)
		}
		got = nil

		// The stream breaks while one exit still settles and hanrel is stopping
		// another container: the first is told once, the second never.
		stopped := time.Now()
		send("b", stopped, kill, "")
		time.Sleep(ms)
		crashed := time.Now()
		send("a", crashed, die, "1")
		gone := errors.New("gone")
		errs <- gone
		e := <-done
		if !errors.Is(e.err, gone) || !e.last.Equal(crashed) {
			t.Errorf("the end of the stream: %+v", e)
		}
		time.Sleep(5 * time.Second)
		listen(e.last)
		send("b", stopped, kill, "") // Docker tells what the lookback asks for
		send("a", crashed, die, "1")
		send("b", time.Now(), die, "143")
		expect("a new stream", one(1, 0, 1))

		// The same for a hanrel that starts while its predecessor's stop goes on.
		errs <- gone
		<-done
		listen(time.Now())
		send("b", stopped, kill, "")
		send("b", time.Now().Add(ms), die, "143")
		expect("a stop from before the start")
		errs <- gone
		<-done
	})
}
