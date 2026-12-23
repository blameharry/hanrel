package cron

import (
	"errors"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/validate"
)

func TestMatches(t *testing.T) {
	at := func(s string) time.Time {
		x, err := time.Parse("2006-01-02 15:04", s)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	// 2026-12-23 is a Wednesday, 2026-12-27 a Sunday.
	for _, tc := range []struct {
		expr, when string
		want       bool
	}{
		{"* * * * *", "2026-12-23 14:07", true},
		{"0 6 * * *", "2026-12-23 06:00", true},
		{"0 6 * * *", "2026-12-23 06:01", false},
		{"*/15 * * * *", "2026-12-23 14:45", true},
		{"*/15 * * * *", "2026-12-23 14:46", false},
		{"5/20 * * * *", "2026-12-23 14:45", true},
		{"5/20 * * * *", "2026-12-23 14:05", true},
		{"5/20 * * * *", "2026-12-23 14:00", false},
		{"0 9-17/4 * * *", "2026-12-23 13:00", true},
		{"0 9-17/4 * * *", "2026-12-23 14:00", false},
		{"0,30 1,2 * * *", "2026-12-23 02:30", true},
		{"0 0 * * 0", "2026-12-27 00:00", true},
		{"0 0 * * 7", "2026-12-27 00:00", true},
		{"0 0 * * 5-7", "2026-12-27 00:00", true},
		{"0 0 * * 1-5", "2026-12-27 00:00", false},
		{"0 0 29 2 *", "2028-02-29 00:00", true},
		{"0 0 * 12 *", "2026-12-23 00:00", true},
		{"0 0 * 11 *", "2026-12-23 00:00", false},
		// Both day fields set: either may match. One of them '*': both must.
		{"0 0 1 * 3", "2026-12-23 00:00", true},
		{"0 0 1 * 3", "2026-12-01 00:00", true},
		{"0 0 1 * 3", "2026-12-24 00:00", false},
		{"0 0 */2 * 3", "2026-12-23 00:00", true},
		{"0 0 */2 * 4", "2026-12-24 00:00", false},
	} {
		s, err := Parse(tc.expr)
		if err != nil {
			t.Errorf("%q: %v", tc.expr, err)
		} else if got := s.Matches(at(tc.when)); got != tc.want {
			t.Errorf("%q at %s = %v", tc.expr, tc.when, got)
		}
	}
	// Any zone is read as UTC.
	s, _ := Parse("30 8 * * *")
	if !s.Matches(time.Date(2026, 12, 23, 14, 0, 0, 0, time.FixedZone("IST", 19800))) {
		t.Error("14:00 IST is 08:30 UTC")
	}
}

func TestParseRejects(t *testing.T) {
	for _, expr := range []string{"", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * 32 * *", "* * * 13 *", "* * * * 8", "*/0 * * * *", "5-1 * * * *", "-1 * * * *", "+1 * * * *", "1- * * * *", ", * * * *", "a * * * *", "@daily", "MON * * * *", "*/a * * * *", "1/2/3 * * * *", "0 0 30 2 *", "0 0 31 4,6 *", "100 * * * *"} {
		if _, err := Parse(expr); !errors.Is(err, validate.ErrInvalid) {
			t.Errorf("%q: %v", expr, err)
		}
	}
}

func TestNext(t *testing.T) {
	const layout = "2006-01-02 15:04:05"
	for _, tc := range []struct{ expr, after, want string }{
		{"* * * * *", "2026-12-23 14:07:31", "2026-12-23 14:08:00"},
		{"0 6 * * *", "2026-12-23 05:59:59", "2026-12-23 06:00:00"},
		{"0 6 * * *", "2026-12-23 06:00:00", "2026-12-24 06:00:00"}, // this minute's run has started
		{"*/15 9-17 * * 1-5", "2026-12-25 17:45:00", "2026-12-28 09:00:00"},
		{"0 6 1 * *", "2026-12-23 14:07:00", "2027-01-01 06:00:00"},
		{"0 0 31 * *", "2027-01-31 00:00:00", "2027-03-31 00:00:00"},
		{"0 0 13 * 5", "2026-12-23 00:00:00", "2026-12-25 00:00:00"}, // either day field
		{"0 0 29 2 *", "2096-03-01 00:00:00", "2104-02-29 00:00:00"}, // 2100 is no leap year
		{"0 0 */31 2 1", "2026-12-23 00:00:00", "2027-02-01 00:00:00"},
		{"0 0 */31 2 1", "2027-02-02 00:00:00", "2038-02-01 00:00:00"},
	} {
		s, err := Parse(tc.expr)
		if err != nil {
			t.Fatal(err)
		}
		after, err := time.Parse(layout, tc.after)
		if err != nil {
			t.Fatal(err)
		}
		got := s.Next(after.In(time.FixedZone("IST", 19800)))
		if got.Format(layout) != tc.want || !s.Matches(got) {
			t.Errorf("%q after %s = %s, want %s", tc.expr, tc.after, got.Format(layout), tc.want)
		}
	}
	if got := (Schedule{}).Next(time.Now()); !got.IsZero() {
		t.Errorf("a schedule that never fires = %s", got)
	}
}
