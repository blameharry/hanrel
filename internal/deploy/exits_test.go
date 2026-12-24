package deploy

import (
	"context"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

func TestRestartsOfLiveApps(t *testing.T) {
	e := setup(t)
	old, err := e.d.Deploy(context.Background(), e.p.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	oldContainer := status(t, e, old.ID).ContainerID
	dep, err := e.d.Deploy(context.Background(), e.p.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	c := status(t, e, dep.ID).ContainerID
	done := make(chan struct{})
	go func() { defer close(done); e.d.RunExits() }()

	at := time.Now()
	crash := runtime.Exits{ID: c, Deploy: dep.ID, Count: 4, Code: 1, OutOfMemory: 1, At: at}
	for end := time.Now().Add(5 * time.Second); !e.r.Exit(crash); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("nobody listens")
		}
	}
	want := func(id string, n int, why string) {
		t.Helper()
		r := status(t, e, id).Restarts
		if r == nil {
			r = &store.Restarts{}
		}
		if r.Count != n || (n > 0 && r.OutOfMemory != 1) || r.Reason != why {
			t.Errorf("restarts: %+v, want %d, %q", r, n, why)
		}
	}
	const full = "the app used all of its 1024 MB of memory and was ended"
	want(dep.ID, 4, full)
	e.r.Exit(crash) // told again after the stream broke
	e.r.Exit(runtime.Exits{Count: 1, ID: "another container", Deploy: dep.ID, Code: 1, At: at.Add(time.Second)})
	e.r.Exit(runtime.Exits{Count: 1, ID: oldContainer, Deploy: old.ID, Code: 1, At: at.Add(time.Second)})
	e.r.Exit(runtime.Exits{Count: 1, ID: "x", Deploy: "d_of_another_hanrel", Code: 1, At: at.Add(time.Second)})
	want(dep.ID, 4, full)
	want(old.ID, 0, "")
	e.r.Exit(runtime.Exits{Count: 1, ID: c, Deploy: dep.ID, Code: 3, At: at.Add(2 * time.Second)})
	want(dep.ID, 5, "the app exited with code 3")

	e.r.Exit(runtime.Exits{Count: 2, ID: c, Deploy: dep.ID, Code: 1, Killed: 1, At: at.Add(3 * time.Second)})
	want(dep.ID, 7, "the app was killed (exit code 137), probably because it used all of its 1024 MB of memory")
	if r := status(t, e, dep.ID).Restarts; r.Killed != 1 {
		t.Errorf("killed: %+v", r)
	}
	e.r.Exit(runtime.Exits{Count: 1, ID: c, Deploy: dep.ID, Code: 3, At: at.Add(4 * time.Second)})
	want(dep.ID, 8, "the app exited with code 3")

	// The reason of the last one does not hide that one was for memory.
	// Other changes of the deploy keep them.
	if err := e.d.Store.UpdateDeploy(status(t, e, dep.ID)); err != nil {
		t.Fatal(err)
	}
	want(dep.ID, 8, "the app exited with code 3")
	e.d.WaitDrains()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunExits outlived WaitDrains")
	}
}
