// Package cron parses five field cron expressions and tells whether a minute
// matches one. Times are UTC.
package cron

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/validate"
)

// Schedule is a parsed expression: one bit per allowed value of each field.
type Schedule struct {
	minute, hour, dom, month, dow uint64
	// anyDom and anyDow are set when that field starts with '*'. When neither
	// does, a day matches if either field allows it, as in every cron.
	anyDom, anyDow bool
}

var fields = [5]struct {
	name     string
	min, max int
}{{"minute", 0, 59}, {"hour", 0, 23}, {"day of month", 1, 31}, {"month", 1, 12}, {"day of week", 0, 7}}

// Parse reads "minute hour day-of-month month day-of-week". A field is a comma
// separated list of *, n or a-b, each with an optional /step. Day of week is
// 0 to 7, Sunday being 0 or 7.
// ponytail: numbers only, no names (MON), no @daily and no time zones.
func Parse(expr string) (Schedule, error) {
	bad := func(why string) (Schedule, error) {
		return Schedule{}, fmt.Errorf("%w: schedule: %s", validate.ErrInvalid, why)
	}
	parts := strings.Fields(expr)
	if len(expr) > 255 || len(parts) != 5 {
		return bad("must have 5 fields: minute hour day-of-month month day-of-week")
	}
	var sets [5]uint64
	for i, p := range parts {
		f := fields[i]
		for item := range strings.SplitSeq(p, ",") {
			set, ok := parseItem(item, f.min, f.max)
			if !ok {
				return bad(fmt.Sprintf("%s must be *, n, a-b or a list of these, from %d to %d, with an optional /step", f.name, f.min, f.max))
			}
			sets[i] |= set
		}
	}
	if sets[4]&(1<<7) != 0 {
		sets[4] |= 1 // 7 is Sunday too
	}
	s := Schedule{sets[0], sets[1], sets[2], sets[3], sets[4], parts[2][0] == '*', parts[4][0] == '*'}
	if !s.possible() {
		return bad("never matches a real date")
	}
	return s, nil
}

func parseItem(item string, lo, hi int) (uint64, bool) {
	rng, stepStr, hasStep := strings.Cut(item, "/")
	step := 1
	if hasStep {
		var ok bool
		if step, ok = number(stepStr); !ok || step < 1 || step > hi {
			return 0, false
		}
	}
	from, to := lo, hi
	if rng != "*" {
		a, b, isRange := strings.Cut(rng, "-")
		var ok bool
		if from, ok = number(a); !ok {
			return 0, false
		}
		switch {
		case isRange:
			if to, ok = number(b); !ok {
				return 0, false
			}
		case !hasStep: // "5/10" runs to the end of the range, a plain "5" does not
			to = from
		}
	}
	if from < lo || to > hi || from > to {
		return 0, false
	}
	var set uint64
	for v := from; v <= to; v += step {
		set |= 1 << v
	}
	return set, true
}

// number reads 1 or 2 digits: no sign, no spaces.
func number(s string) (int, bool) {
	if len(s) == 0 || len(s) > 2 || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

// possible reports whether any date matches: "0 0 30 2 *" never does.
func (s Schedule) possible() bool {
	if !s.anyDow || s.anyDom {
		return true // some weekday of an allowed month matches
	}
	days := [13]int{0, 31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}
	for m := 1; m <= 12; m++ {
		if s.month&(1<<m) == 0 {
			continue
		}
		for d := 1; d <= days[m]; d++ {
			if s.dom&(1<<d) != 0 {
				return true
			}
		}
	}
	return false
}

func has(set uint64, v int) bool { return set&(1<<v) != 0 }

// day reports whether the schedule fires on t's day, if its month allows it.
func (s Schedule) day(t time.Time) bool {
	dom, dow := has(s.dom, t.Day()), has(s.dow, int(t.Weekday()))
	if s.anyDom || s.anyDow {
		return dom && dow
	}
	return dom || dow
}

// Matches reports whether the schedule fires in t's minute, in UTC.
func (s Schedule) Matches(t time.Time) bool {
	t = t.UTC()
	return has(s.minute, t.Minute()) && has(s.hour, t.Hour()) && has(s.month, int(t.Month())) && s.day(t)
}

// Next is the first minute after t's in which the schedule fires, in UTC, or
// the zero time if that is over 40 years away.
func (s Schedule) Next(t time.Time) time.Time {
	t = t.UTC().Truncate(time.Minute).Add(time.Minute)
	for end := t.AddDate(40, 0, 0); t.Before(end); {
		switch y, m, d := t.Date(); {
		case !has(s.month, int(m)):
			t = time.Date(y, m+1, 1, 0, 0, 0, 0, time.UTC)
		case !s.day(t):
			t = time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)
		case !has(s.hour, t.Hour()):
			t = t.Truncate(time.Hour).Add(time.Hour)
		case !has(s.minute, t.Minute()):
			t = t.Add(time.Minute)
		default:
			return t
		}
	}
	return time.Time{}
}
