package runtimetest

import "testing"

func TestBlocked(t *testing.T) {
	for _, c := range []struct {
		opts []string
		want bool
	}{
		{[]string{"name=apparmor", "name=seccomp,profile=builtin", "name=cgroupns"}, true},                   // GitHub ubuntu runner
		{[]string{"name=apparmor", "name=seccomp,profile=builtin", "name=rootless", "name=cgroupns"}, false}, // rootless job
		{[]string{"name=seccomp,profile=unconfined", "name=cgroupns"}, false},                                // Docker Desktop
	} {
		if got := blocked(c.opts); got != c.want {
			t.Errorf("blocked(%q) = %v", c.opts, got)
		}
	}
}
