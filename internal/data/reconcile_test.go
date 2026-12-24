package data

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

func (f fixture) reconcileAt(d time.Duration) {
	f.m.Reconcile(context.Background(), time.Now().Add(d))
	f.m.Wait()
}

func (f fixture) runs(db store.Database) bool { return f.r.State(Container(db.ID)) == "running" }

func TestReconcileDatabases(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	main, cache, broken := f.create(t, "main", store.Postgres), f.create(t, "cache", store.Redis), f.create(t, "broken", store.Redis)
	if err := f.st.SetDatabaseStatus(broken.ID, store.DBFailed, "as it was"); err != nil {
		t.Fatal(err)
	}
	turns := 0
	f.m.Turn = func(ctx context.Context, projectID, previewID string, start func(context.Context) error) error {
		if turns++; projectID != f.p.ID || previewID != "" {
			t.Errorf("turn of %q %q", projectID, previewID)
		}
		return start(ctx)
	}
	f.reconcileAt(0)
	if turns != 0 {
		t.Fatal("started what runs")
	}
	if err := errors.Join(f.r.Stop(ctx, Container(main.ID)), f.r.Halt(ctx, Container(cache.ID), 0), f.r.Stop(ctx, Container(broken.ID))); err != nil {
		t.Fatal(err)
	}
	unlock := f.m.lock(main.ID) // at work on it, such as a restore
	f.reconcileAt(0)
	unlock()
	if f.runs(main) || !f.runs(cache) || f.runs(broken) {
		t.Fatalf("main %v (locked), cache %v, broken %v (it had failed before)", f.runs(main), f.runs(cache), f.runs(broken))
	}

	f.r.Fail("StartDatabase", errors.New("no such image"))
	turns = 0
	for m := range 8 {
		f.reconcileAt(time.Duration(m) * 61 * time.Second)
	}
	if turns != 4 || f.get(t, main.ID).Status != store.DBFailed { // after 0, 1, 3 and 7 minutes
		t.Fatalf("%d tries, %+v", turns, f.get(t, main.ID))
	}
	f.r.Fail("StartDatabase", nil)
	f.reconcileAt(time.Hour)
	if got := f.get(t, main.ID); !f.runs(main) || got.Status != store.DBAvailable || got.Error != "" {
		t.Fatalf("%+v", got)
	}

	// Its volume is gone: never an empty one in its place.
	if err := f.r.Stop(ctx, Container(main.ID)); err != nil {
		t.Fatal(err)
	}
	f.r.LoseVolume(main.Volume)
	f.reconcileAt(3 * time.Hour)
	if f.runs(main) || f.get(t, main.ID).Status != store.DBFailed {
		t.Fatalf("started without its volume: %+v", f.get(t, main.ID))
	}
}

func TestReconcilePreviewServer(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	db := f.create(t, "main", store.Postgres)
	a, b := f.preview(t, f.p, "a", false), f.preview(t, f.p, "b", false)
	for _, pv := range []store.Preview{a, b} {
		if _, err := f.ready(pv, db); err != nil {
			t.Fatal(err)
		}
	}
	srv, awake := f.server(t), map[string]bool{}
	f.m.Awake = func(_, previewID string) bool { return awake[previewID] }
	if err := f.r.Stop(ctx, srv); err != nil {
		t.Fatal(err)
	}
	f.reconcileAt(0)
	if _, on := f.r.Running(srv); on {
		t.Fatal("started while every preview sleeps")
	}
	awake[a.ID] = true
	f.reconcileAt(0)
	if _, on := f.r.Running(srv); !on || f.r.Connected(srv, "net-a") != "main" {
		t.Fatalf("running %v, on net-a as %q", on, f.r.Connected(srv, "net-a"))
	}

	// One stopped for its disk stays stopped.
	ps, err := f.st.PreviewServers()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.stopServer(ctx, ps[0], "too big"); err == nil {
		t.Fatal("no reason")
	}
	f.reconcileAt(2 * time.Hour)
	if f.r.State(srv) != "stopped" {
		t.Fatal("started against the disk limit")
	}
}

// A start the box refuses is no failed try: the database is back at the next look.
func TestRefusedDatabaseDoesNotWait(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Postgres)
	refuse := true
	f.m.Turn = func(ctx context.Context, _, _ string, start func(context.Context) error) error {
		if refuse {
			return fmt.Errorf("%w: memory", deploy.ErrRefused)
		}
		return start(ctx)
	}
	if err := f.r.Stop(context.Background(), Container(db.ID)); err != nil {
		t.Fatal(err)
	}
	for m := range 70 {
		f.reconcileAt(time.Duration(m) * time.Minute)
	}
	if got := f.get(t, db.ID); f.runs(db) || got.Status != store.DBAvailable {
		t.Fatalf("%+v", got)
	}
	refuse = false
	f.reconcileAt(70 * time.Minute)
	if !f.runs(db) {
		t.Fatal("still down a look later")
	}
}

// A server is one thing to repair, however many previews are awake on it: one
// good repair does not make the next wait an hour.
func TestServerRepairIsOneTry(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Postgres)
	for i := range 8 {
		if _, err := f.ready(f.preview(t, f.p, fmt.Sprintf("b%d", i), false), db); err != nil {
			t.Fatal(err)
		}
	}
	srv := f.server(t)
	id := strings.TrimPrefix(srv, "hanrel-")
	for n, want := range []time.Duration{time.Minute, 2 * time.Minute} {
		if err := f.r.Stop(context.Background(), srv); err != nil {
			t.Fatal(err)
		}
		f.reconcileAt(time.Duration(n) * time.Minute)
		if got := f.m.repairs.Wait(id); f.r.State(srv) != "running" || got != want {
			t.Fatalf("repair %d: %s, the next one waits %v, want %v", n+1, f.r.State(srv), got, want)
		}
	}
	for i := range 8 {
		if net := fmt.Sprintf("net-b%d", i); f.r.Connected(srv, net) != "main" {
			t.Fatalf("not on %s", net)
		}
	}
}

// A database that ends by itself is on record, and only its own ends are.
func TestDatabaseExits(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Postgres)
	at := time.Now()
	f.m.Exited(runtime.Exits{Name: Container(db.ID), Count: 2, OutOfMemory: 1, Code: 137, At: at})
	f.m.Exited(runtime.Exits{Name: Container(db.ID), Count: 2, Code: 1, At: at}) // told again
	f.m.Exited(runtime.Exits{Name: Container("db_other"), Count: 1, Code: 1, At: at.Add(time.Second)})
	f.m.Exited(runtime.Exits{Name: "hanrel-bk-team", Count: 1, Code: 1, At: at.Add(time.Second)})
	all, err := f.st.DatabaseStates()
	if err != nil || len(all) != 1 {
		t.Fatalf("%+v %v", all, err)
	}
	if r := all[0].Restarts; r.Count != 2 || !r.At.Equal(at) || r.Reason != "the database used all of its 1024 MB of memory and was ended" {
		t.Errorf("%+v", r)
	}
}
