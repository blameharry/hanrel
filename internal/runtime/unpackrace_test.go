package runtime

import (
	"errors"
	"testing"
)

func TestOnceMore(t *testing.T) {
	race := errors.New(`Error response from daemon: apply layer error for "docker.io/hanrel/app:d_1": failed to prepare extraction snapshot "extract-1-a sha256:cd64b6e5cd64b6e5cd64b6e5cd64b6e5cd64b6e5cd64b6e5cd64b6e5cd64b6e5": NotFound: parent snapshot sha256:454d8bd0454d8bd0454d8bd0454d8bd0454d8bd0454d8bd0454d8bd0454d8bd0 does not exist: not found`)
	other := errors.New("No such image: hanrel/app:d_1")
	for name, tc := range map[string]struct {
		errs  []error
		calls int
		want  error
	}{
		"works":         {[]error{nil}, 1, nil},
		"race":          {[]error{race, nil}, 2, nil},
		"race twice":    {[]error{race, race, nil}, 2, ErrUnpackRace},
		"race, then no": {[]error{race, other}, 2, other},
		"another error": {[]error{other, nil}, 1, other},
	} {
		calls, cleaned := 0, 0
		_, err := onceMore(func() (int, error) { calls++; return calls, tc.errs[calls-1] }, func() { cleaned = calls })
		if calls != tc.calls || !errors.Is(err, tc.want) || (tc.want != ErrUnpackRace && errors.Is(err, ErrUnpackRace)) {
			t.Errorf("%s: %d calls, %v", name, calls, err)
		}
		if want := tc.calls - 1; cleaned != want { // between the two tries, and only then
			t.Errorf("%s: cleaned up after call %d, want %d", name, cleaned, want)
		}
	}
}
