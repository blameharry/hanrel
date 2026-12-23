package data

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/data/datatest"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

func (f fixture) preview(t *testing.T, p store.Project, branch string, fork bool) store.Preview {
	t.Helper()
	in := store.Preview{ProjectID: p.ID, Branch: branch, Label: p.Name + "-git-" + branch, Fork: fork}
	if fork {
		in.PR = 7
	}
	pv, err := f.st.EnsurePreview(in)
	if err != nil {
		t.Fatal(err)
	}
	return pv
}

// ready gives pv each of dbs, as a deploy does.
func (f fixture) ready(pv store.Preview, dbs ...store.Database) (cs []deploy.Conn, err error) {
	for _, db := range dbs {
		c, err := f.m.PreviewConn(db, pv, "net-"+pv.Branch)
		if err != nil {
			return nil, err
		}
		cs = append(cs, c)
	}
	_, err = f.m.ReadyPreview(context.Background(), pv)
	return cs, err
}

func (f fixture) server(t *testing.T) string {
	t.Helper()
	all, err := f.st.PreviewServers()
	if err != nil || len(all) != 1 {
		t.Fatalf("preview servers: %+v %v", all, err)
	}
	return Container(all[0].ID)
}

// Previews share one server that is not production's, each with a database and
// role of its own, and the server goes with the last of them.
func TestPreviewServer(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	db, second := f.create(t, "main", store.Postgres), f.create(t, "events", store.Postgres)
	before := len(f.r.Execs(""))
	a, b := f.preview(t, f.p, "a", false), f.preview(t, f.p, "b", true)
	other, err := f.st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "blog", RepoURL: "https://github.com/a/c"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ready(f.preview(t, other, "a", false), db); err == nil {
		t.Fatal("another project's preview got a database")
	}
	if has, err := f.m.ReadyPreview(ctx, a); has || err != nil {
		t.Fatalf("a preview without databases: %v %v", has, err)
	}

	// A database only the branch declares has no ID, and goes there too.
	branchOnly := store.Database{ProjectID: f.p.ID, Name: "extra", Engine: store.Postgres}
	ca, err := f.ready(a, db, second, branchOnly)
	if err != nil {
		t.Fatal(err)
	}
	cb, err := f.ready(b, db)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, c := range append(ca, cb...) {
		if c.User == deploy.PostgresApp || c.User != c.Database || seen[c.User] || seen[c.Password] {
			t.Fatalf("not a role, database and password of its own: %+v", c)
		}
		seen[c.User], seen[c.Password] = true, true
	}
	srv := f.server(t)
	if f.r.Connected(srv, "net-a") != "main,events,extra" || f.r.Connected(srv, "net-b") != "main" {
		t.Fatalf("connected as %q and %q", f.r.Connected(srv, "net-a"), f.r.Connected(srv, "net-b"))
	}
	for _, e := range f.r.Execs("")[before:] {
		if e.Container != srv {
			t.Errorf("%v ran on %s, not the preview server", e.Cmd, e.Container)
		}
		for pw := range seen {
			if strings.HasPrefix(pw, "pd_") {
				continue
			}
			if strings.Contains(strings.Join(e.Cmd, " "), pw) {
				t.Errorf("password in the argv of %s", e.Cmd[0])
			}
		}
	}
	if spec, _ := f.r.Running(srv); spec.Limits.MemoryBytes != previewServerConfig.MemoryMB<<20 || spec.Volume.Name != srv || strings.Contains(spec.Network, "net-") {
		t.Fatalf("server: %+v", spec)
	}

	// The next push finds the same ones, and makes nothing.
	made := len(f.r.Execs("psql"))
	if again, err := f.ready(a, db, second, branchOnly); err != nil || again[0] != ca[0] || len(f.r.Execs("psql")) != made {
		t.Fatalf("second push: %v", err)
	}
	// A failed seed starts over.
	if err := f.m.ResetPreview(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ready(a, db); err != nil || len(f.r.Execs("psql")) != made+3 {
		t.Fatalf("after a reset: %v, %d", err, len(f.r.Execs("psql"))-made)
	}

	// A stopped preview is off its network, stays off when the server is
	// recreated, and comes back with its data.
	if err := f.st.RetirePreview(a.ID, "stopped"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.DetachPreview(ctx, a.ID); err != nil || f.r.Connected(srv, "net-a") != "" {
		t.Fatalf("detach: %v", err)
	}
	made = len(f.r.Execs("psql"))
	_ = f.r.Halt(ctx, srv, 0)
	c := f.preview(t, f.p, "c", false)
	if _, err := f.ready(c, db); err != nil || f.r.Connected(srv, "net-b") != "main" || f.r.Connected(srv, "net-a") != "" {
		t.Fatalf("a recreated server is on net-b as %q, net-a as %q: %v", f.r.Connected(srv, "net-b"), f.r.Connected(srv, "net-a"), err)
	}
	if err := f.st.ActivatePreview(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ready(a, db); err != nil || f.r.Connected(srv, "net-a") == "" || len(f.r.Execs("psql")) != made+1 {
		t.Fatalf("a stopped preview does not come back with its data: %v, on its network as %q, %d", err, f.r.Connected(srv, "net-a"), len(f.r.Execs("psql"))-made)
	}

	// Its volume lost, the server and every database on it start from nothing.
	f.r.LoseVolume(srv)
	if _, err := f.ready(b, db); err != nil {
		t.Fatal(err)
	}
	if p, _ := f.st.PreviewDatabases(b.ID); !p[0].Ready {
		t.Fatal("not made again")
	}
	if p, _ := f.st.PreviewDatabases(c.ID); p[0].Ready {
		t.Fatal("a lost database counts as made")
	}

	// A failed drop stays on record, and the next start of hanrel finishes it,
	// for closed previews only.
	f.r.OnExec = func(datatest.Exec, io.Writer) error { return errors.New("down") }
	if err := f.m.DropPreview(ctx, a.ID); err == nil {
		t.Fatal("a failed drop passed")
	}
	f.r.OnExec = nil
	if pds, _ := f.st.PreviewDatabases(a.ID); len(pds) != 3 {
		t.Fatalf("forgotten: %+v", pds)
	}
	if err := f.st.RetirePreview(a.ID, "closed"); err != nil {
		t.Fatal(err)
	}
	done, err := f.m.Restore()
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if pds, _ := f.st.PreviewDatabases(""); len(pds) != 2 || f.r.Connected(srv, "net-a") != "" || f.r.Connected(srv, "net-b") == "" {
		t.Fatalf("after the sweep: %+v", pds)
	}

	// Deleting production's database takes nothing from a preview. The last
	// preview takes the server with it.
	if err := f.m.Delete(f.tok, db, true); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if err := f.m.DropPreview(ctx, b.ID); err != nil || f.r.State(srv) != "running" {
		t.Fatalf("the server went before its last preview: %v", err)
	}
	if err := f.m.DropPreview(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	vols, _ := f.r.VolumeNames(ctx)
	if all, _ := f.st.PreviewServers(); len(all) != 0 || f.r.State(srv) != "gone" || strings.Contains(strings.Join(vols, " "), srv) {
		t.Fatalf("left behind: %+v, %v", all, vols)
	}
}

// The preview server sleeps when no preview that uses it is awake, and a wake
// brings it back on every network.
func TestPreviewServerSleeps(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	db, cache := f.create(t, "main", store.Postgres), f.create(t, "cache", store.Redis)
	a, b := f.preview(t, f.p, "a", false), f.preview(t, f.p, "b", false)
	for _, pv := range []store.Preview{a, b} {
		if _, err := f.ready(pv, db, cache); err != nil {
			t.Fatal(err)
		}
	}
	srv, awake, start := f.server(t), map[string]bool{b.ID: true}, time.Now()
	f.m.Awake = func(projectID, previewID string) bool { return projectID == f.p.ID && awake[previewID] }
	at := func(d time.Duration, want string) {
		t.Helper()
		f.m.SleepServers(ctx, start.Add(d))
		if got := f.r.State(srv); got != want {
			t.Fatalf("after %v: %s, want %s", d, got, want)
		}
	}
	at(time.Hour, "running") // b is awake
	awake[b.ID] = false
	at(time.Minute, "running")
	at(serverPauseAfter+time.Minute, "paused")
	at(serverHaltAfter+time.Minute, "stopped")

	if f.m.StopIdleServers(ctx) {
		t.Fatal("stopped one that is stopped, so a wait for memory never ends")
	}

	cs, err := f.m.Companions(ctx, f.p.ID, a.ID)
	if err != nil || len(cs) != 2 {
		t.Fatalf("companions: %+v %v", cs, err)
	}
	own := 0
	for _, c := range cs {
		if c.Container == srv {
			t.Fatal("one preview falling asleep would stop the server of all")
		}
		if c.Container != "" {
			own++
			_ = f.r.Halt(ctx, c.Container, 0)
		}
		if err := c.Up(ctx); err != nil {
			t.Fatal(err)
		}
		if c.Container != "" && f.r.State(c.Container) != "running" {
			t.Fatal("its Redis is not up after a wake")
		}
	}
	if own != 1 || f.r.State(srv) != "running" || f.r.Connected(srv, "net-a") != "main" || f.r.Connected(srv, "net-b") != "main" {
		t.Fatalf("after a wake: %s, net-a %q, net-b %q", f.r.State(srv), f.r.Connected(srv, "net-a"), f.r.Connected(srv, "net-b"))
	}
	// Memory is short: an idle one stops at once, one in use does not.
	awake[a.ID] = true
	if f.m.StopIdleServers(ctx) || f.r.State(srv) != "running" {
		t.Fatal("stopped under an awake preview")
	}
	awake[a.ID] = false
	if !f.m.StopIdleServers(ctx) || f.r.State(srv) != "stopped" {
		t.Fatal("an idle server keeps its memory")
	}
	if cs, err := f.m.Companions(ctx, f.p.ID, ""); err != nil || len(cs) != 0 {
		t.Fatal("production has companions")
	}
}

func TestPreviewRedis(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	db := f.create(t, "cache", store.Redis)
	a, fork := f.preview(t, f.p, "a", false), f.preview(t, f.p, "f", true)
	ca, err := f.ready(a, db)
	if err != nil {
		t.Fatal(err)
	}
	cf, err := f.ready(fork, db)
	if err != nil || cf[0].Password == ca[0].Password {
		t.Fatalf("fork: %v", err)
	}
	pds, _ := f.st.PreviewDatabases(a.ID)
	name := Container(pds[0].ID)
	spec, ok := f.r.Running(name)
	if !ok || spec.Network != "net-a" || spec.Volume.Name != "" || spec.Scratch != "/data" || spec.Limits != previewRedisLimits {
		t.Fatalf("%+v", spec)
	}
	if all := strings.Join(append(spec.Entrypoint, spec.Cmd...), " "); strings.Contains(all, ca[0].Password) || !strings.Contains(all, "allkeys-lru") {
		t.Fatalf("argv: %s", all)
	}
	if err := f.m.DetachPreview(ctx, a.ID); err != nil || f.r.State(name) != "gone" {
		t.Fatalf("a stopped preview keeps its network in use: %v", err)
	}
	// A push that asks for another version gets a new one, and the old one goes.
	db.Version = "7"
	if _, err := f.ready(a, db); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	if pds, _ = f.st.PreviewDatabases(a.ID); len(pds) != 1 || pds[0].Version != "7" {
		t.Fatalf("%+v", pds)
	}
	if err := errors.Join(f.m.DropPreview(ctx, a.ID), f.m.DropPreview(ctx, fork.ID)); err != nil {
		t.Fatal(err)
	}
	if pds, _ := f.st.PreviewDatabases(""); len(pds) != 0 {
		t.Fatalf("left: %+v", pds)
	}
}

// With previewCopy a preview starts with the data of the newest backup.
// Production's server is not asked for anything, and a fork gets none of it.
func TestPreviewCopy(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Postgres)
	owner := f.tok
	owner.Role = store.RoleOwner
	turn := func(on bool) {
		t.Helper()
		if _, err := f.m.Configure(owner, db, func(c *store.DatabaseConfig) error { c.PreviewCopy = on; return nil }); err != nil {
			t.Fatal(err)
		}
		f.m.Wait()
	}
	turn(true)
	a, fork := f.preview(t, f.p, "a", false), f.preview(t, f.p, "f", true)
	if _, err := f.ready(fork, db); err != nil || len(f.r.Execs("--single-transaction")) != 0 {
		t.Fatalf("a fork gets an empty database: %v", err)
	}
	if _, err := f.ready(a, db); err == nil || !strings.Contains(err.Error(), "no backup") {
		t.Fatalf("copied without a backup: %v", err)
	}
	if _, err := f.m.Backup(f.tok, db); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	before := len(f.r.Execs(""))
	cs, err := f.ready(a, db) // it was not ready, so it starts over
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range f.r.Execs("")[before:] {
		if e.Container == Container(db.ID) {
			t.Fatalf("production ran %v", e.Cmd)
		}
	}
	if e := f.r.Execs("--single-transaction"); len(e) != 1 || !strings.Contains(strings.Join(e[0].Cmd, " "), "-U "+cs[0].User+" -d "+cs[0].Database) {
		t.Fatalf("copied with %+v", e)
	}
	if _, err := f.ready(a, db); err != nil || len(f.r.Execs("--single-transaction")) != 1 {
		t.Fatalf("copied again: %v", err)
	}

	// A visitor's wake never copies; and once an owner has turned it off, a
	// preview that starts over is empty.
	if err := f.m.ResetPreview(a.ID); err != nil {
		t.Fatal(err)
	}
	cs2, err := f.m.Companions(context.Background(), f.p.ID, a.ID)
	if err != nil || len(cs2) != 1 {
		t.Fatalf("%+v %v", cs2, err)
	}
	if err := cs2[0].Up(context.Background()); err == nil || len(f.r.Execs("--single-transaction")) != 1 {
		t.Fatalf("a wake copied: %v", err)
	}
	turn(false)
	if _, err := f.ready(a, db); err != nil || len(f.r.Execs("--single-transaction")) != 1 {
		t.Fatalf("copied after it was turned off: %v", err)
	}
}

// While one preview is filled, the others wake, and one that waits for it stops
// waiting when its context ends.
func TestCopyBlocksNoOther(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Postgres)
	owner := f.tok
	owner.Role = store.RoleOwner
	if _, err := f.m.Backup(f.tok, db); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	a, b := f.preview(t, f.p, "a", false), f.preview(t, f.p, "b", false)
	if _, err := f.ready(b, db); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Configure(owner, db, func(c *store.DatabaseConfig) error { c.PreviewCopy = true; return nil }); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	copying, release := make(chan struct{}), make(chan struct{})
	f.r.OnExec = func(e datatest.Exec, _ io.Writer) error {
		if strings.Contains(strings.Join(e.Cmd, " "), "--single-transaction") {
			close(copying)
			<-release
		}
		return nil
	}
	done := make(chan error)
	go func() { _, err := f.ready(a, db); done <- err }()
	<-copying
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cs, err := f.m.Companions(ctx, f.p.ID, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := cs[0].Up(ctx); err != nil {
		t.Errorf("another preview's wake during a copy: %v", err)
	}
	short, stop := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer stop()
	if _, err := f.m.ReadyPreview(short, a); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a second deploy of the same preview: %v", err)
	}
	// Turned off while it runs: the preview ends up empty.
	made := len(f.r.Execs("psql"))
	if _, err := f.st.ChangeDatabaseConfig(owner, db, func(c *store.DatabaseConfig) error { c.PreviewCopy = false; return nil }); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil || len(f.r.Execs("psql")) != made+1 {
		t.Errorf("turned off during the copy: %v, %d", err, len(f.r.Execs("psql"))-made)
	}
}

// Over its cap, with the box low on disk, or when it cannot be measured, the
// preview server is stopped with the reason, and runs again once that is over.
// Production's never is.
func TestPreviewDisk(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	db := f.create(t, "main", store.Postgres)
	a, b := f.preview(t, f.p, "a", false), f.preview(t, f.p, "b", false)
	for _, pv := range []store.Preview{a, b} {
		if _, err := f.ready(pv, db); err != nil {
			t.Fatal(err)
		}
	}
	srv := f.server(t)
	check := func() {
		f.m.CheckServers()
		f.m.Wait()
	}
	uses := func(n int64, err error) func(string) (int64, error) {
		return func(string) (int64, error) { return n, err }
	}
	for what, x := range map[string]struct {
		disk func(string) (int64, error)
		free uint64
	}{
		"uses 11.0 GiB of the 10.0 GiB":       {uses(11<<30, nil), 50 << 30},
		"the box has 4.0 GiB":                 {uses(0, errors.New("it is not even asked")), 4 << 30},
		"could not be measured, so it cannot": {uses(0, errors.New("too slow")), 50 << 30},
	} {
		f.r.Disk, f.m.Free = x.disk, func(string) (uint64, error) { return x.free, nil }
		check()
		all, err := f.m.PreviewServers(f.p.ID)
		if err != nil || len(all) != 1 || !strings.Contains(all[0].Error, what) || f.r.State(srv) != "stopped" {
			t.Fatalf("%s: %+v %v, %s", what, all, err, f.r.State(srv))
		}
		if _, err := f.ready(a, db); err == nil || !strings.Contains(err.Error(), what) || f.r.State(srv) != "stopped" {
			t.Fatalf("a deploy meanwhile: %v, %s", err, f.r.State(srv))
		}
		if f.r.State(Container(db.ID)) != "running" {
			t.Fatal("production's database was stopped")
		}
		f.r.Disk, f.m.Free = nil, nil
		if _, err := f.ready(a, db); err != nil || f.r.State(srv) != "running" {
			t.Fatalf("when it is over: %v, %s", err, f.r.State(srv))
		}
		if all, _ := f.m.PreviewServers(f.p.ID); all[0].Error != "" {
			t.Fatalf("the error stays: %+v", all)
		}
	}

	// One try that fails is not enough, nor is a caller that gave up.
	tries := 0
	f.r.Disk = func(string) (int64, error) {
		if tries++; tries == 1 {
			return 0, errors.New("busy")
		}
		return 1 << 30, nil
	}
	check()
	gone, cancel := context.WithCancel(ctx)
	f.r.Disk = func(string) (int64, error) { cancel(); return 0, gone.Err() }
	if _, err := f.m.ReadyPreview(gone, a); !errors.Is(err, context.Canceled) || tries != 2 || f.r.State(srv) != "running" {
		t.Fatalf("%v after %d tries, %s", err, tries, f.r.State(srv))
	}
	f.r.Disk = nil

	// Low on disk it stops whatever is at work on it, a long teardown say.
	unlock := f.m.lock(strings.TrimPrefix(srv, "hanrel-"))
	f.m.Free = func(string) (uint64, error) { return 1 << 30, nil }
	check()
	unlock()
	if f.r.State(srv) != "stopped" {
		t.Fatal("a held lock keeps it writing to a full disk")
	}
	f.m.Free = nil

	// Closing a preview works while it is over, or nothing would free the space.
	f.r.Disk = uses(11<<30, nil)
	if err := f.st.RetirePreview(a.ID, "closed"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.DropPreview(ctx, a.ID); err != nil {
		t.Fatalf("closing a preview while over the cap: %v", err)
	}
	if other, err := f.m.PreviewServers("p_other"); err != nil || len(other) != 0 {
		t.Fatalf("another project's: %+v %v", other, err)
	}
}

// An awake preview whose server was stopped for the disk gets it back by itself
// once there is room, on its network, and not before.
func TestStoppedServerComesBack(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Postgres)
	a := f.preview(t, f.p, "a", false)
	if _, err := f.ready(a, db); err != nil {
		t.Fatal(err)
	}
	srv, awake, memory, free := f.server(t), true, true, uint64(4<<30)
	f.m.Awake = func(string, string) bool { return awake }
	f.m.MemoryFree = func() bool { return memory }
	f.m.Free = func(string) (uint64, error) { return free, nil }
	f.m.CheckServers()
	f.m.Wait()
	now := time.Now()
	f.m.clock = func() time.Time { return now }
	later := now.Add(reviveAfter + time.Minute)
	try := func(what string, at time.Time, want string) {
		t.Helper()
		now = at
		f.m.ReviveServers()
		f.m.Wait()
		if got := f.r.State(srv); got != want {
			t.Fatalf("%s: %s, want %s", what, got, want)
		}
	}
	try("the box is still low", later, "stopped")
	free = 5<<30 + 100<<20
	try("barely over the floor", later, "stopped")
	free = 50 << 30
	try("a moment later", later.Add(-2*time.Minute), "stopped")
	memory = false
	try("memory is short", later, "stopped")
	memory, awake = true, false
	try("nobody needs it", later, "stopped")
	awake = true
	try("there is room", later, "running")
	if all, _ := f.m.PreviewServers(f.p.ID); all[0].Error != "" || f.r.Connected(srv, "net-a") != "main" {
		t.Fatalf("%+v, on the preview's network as %q", all[0], f.r.Connected(srv, "net-a"))
	}

	// Over its cap it cannot have shrunk: no start in vain every few minutes.
	f.r.Disk = func(string) (int64, error) { return 11 << 30, nil }
	f.m.CheckServers()
	f.m.Wait()
	starts := len(f.r.Execs("du -sk"))
	try("over its cap", later.Add(24*time.Hour), "stopped")
	if len(f.r.Execs("du -sk")) != starts {
		t.Fatal("it was started to find out")
	}
}

// A comeback that ends in a stop, or a start that fails, is tried less and less
// often, until the server has run well for some minutes.
func TestComebackWaitsLonger(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Postgres)
	if _, err := f.ready(f.preview(t, f.p, "a", false), db); err != nil {
		t.Fatal(err)
	}
	srv, now := f.server(t), time.Now()
	f.m.clock = func() time.Time { return now }
	blind := func(string) (int64, error) { return 0, errors.New("too slow") }
	hours := func(n int) (starts int) {
		t.Helper()
		step := time.Duration(min(n, 5)) * time.Minute // coarser over a long time
		for range time.Duration(n) * time.Hour / step {
			now = now.Add(step)
			before := f.r.Starts()
			f.m.ReviveServers()
			f.m.Wait()
			f.m.CheckServers()
			f.m.Wait()
			starts += f.r.Starts() - before
		}
		return starts
	}
	f.r.Disk = blind
	f.m.CheckServers()
	f.m.Wait()
	if n := hours(1); n < 2 || n > 4 { // after 5, 15 and 35 minutes
		t.Fatalf("%d starts in the first hour of a server that cannot be measured", n)
	}
	if n := hours(24); n < 5 || n > 9 {
		t.Fatalf("%d starts in the next day", n)
	}
	// One that cannot start at all is no different.
	f.r.Fail("StartDatabase", errors.New("no such image"))
	f.r.FailedStarts = 0
	if hours(24); f.r.FailedStarts < 5 || f.r.FailedStarts > 7 {
		t.Fatalf("%d failed starts in a day", f.r.FailedStarts)
	}
	// It comes back, passes the check at its start, and is blinded again by its
	// previews: that was not a good run.
	f.r.Fail("StartDatabase", nil)
	f.r.Disk = nil
	for f.r.State(srv) != "running" {
		now = now.Add(time.Minute)
		f.m.ReviveServers()
		f.m.Wait()
	}
	f.r.Disk = blind
	f.m.CheckServers()
	f.m.Wait()
	if n := hours(3); n != 0 {
		t.Fatalf("a check at the start reset the wait: %d starts", n)
	}
	// A good run does reset it.
	f.r.Disk = nil
	hours(5)
	f.r.Disk = blind
	f.m.CheckServers()
	f.m.Wait()
	if n := hours(1); n < 2 {
		t.Fatalf("%d starts in an hour after a good run", n)
	}
}

// When the disk was low for all projects at once, their servers come back one by
// one, each only if there is still memory after the last.
func TestServersComeBackOneByOne(t *testing.T) {
	f := setup(t)
	free := uint64(50 << 30)
	f.m.Free = func(string) (uint64, error) { return free, nil }
	for i := range 4 {
		p, err := f.st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: fmt.Sprintf("p%d", i), RepoURL: "https://github.com/a/c"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.ready(f.preview(t, p, "x", false), store.Database{ProjectID: p.ID, Name: "main", Engine: store.Postgres}); err != nil {
			t.Fatal(err)
		}
	}
	running := func() (n int) {
		all, _ := f.st.PreviewServers()
		for _, ps := range all {
			if f.r.State(Container(ps.ID)) == "running" {
				n++
			}
		}
		return n
	}
	f.m.MemoryFree = func() bool { return running() < 2 } // room for two
	free = 1 << 30
	f.m.CheckServers()
	f.m.Wait()
	if n := running(); n != 0 {
		t.Fatalf("%d run on a full disk", n)
	}
	free = 50 << 30
	now := time.Now().Add(time.Hour)
	f.m.clock = func() time.Time { return now }
	for round, want := range []int{1, 2, 2, 2} {
		f.m.ReviveServers()
		f.m.Wait()
		if n := running(); n != want {
			t.Fatalf("round %d: %d servers run, want %d", round+1, n, want)
		}
	}
}

// A server that is slow to answer holds up no other project's check, and the
// next round does not wait for it either.
func TestDiskChecksRunSideBySide(t *testing.T) {
	f := setup(t)
	other, err := f.st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "blog", RepoURL: "https://github.com/a/c"})
	if err != nil {
		t.Fatal(err)
	}
	servers := map[string]string{}
	for _, p := range []store.Project{f.p, other} {
		g := f
		g.p = p
		if _, err := g.ready(g.preview(t, p, "x", false), store.Database{ProjectID: p.ID, Name: "main", Engine: store.Postgres}); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := f.st.PreviewServers()
	for _, ps := range all {
		servers[ps.ProjectID] = Container(ps.ID)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	f.r.Disk = func(name string) (int64, error) {
		if name == servers[f.p.ID] {
			close(entered)
			<-release
			return 1 << 30, nil
		}
		return 11 << 30, nil
	}
	f.m.CheckServers()
	<-entered
	f.m.CheckServers() // must not enter it again
	for end := time.Now().Add(5 * time.Second); f.r.State(servers[other.ID]) != "stopped"; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the other project's server waits for the slow one")
		}
	}
	close(release)
	f.m.Wait()
}

// A database that cannot be dropped goes with the server's volume once only
// closed previews are left on it.
func TestStuckDropGoesWithTheServer(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	db := f.create(t, "main", store.Postgres)
	a, b := f.preview(t, f.p, "a", false), f.preview(t, f.p, "b", false)
	for _, pv := range []store.Preview{a, b} {
		if _, err := f.ready(pv, db); err != nil {
			t.Fatal(err)
		}
	}
	srv := f.server(t)
	f.r.OnExec = func(e datatest.Exec, _ io.Writer) error {
		if strings.Contains(e.Stdin, "DROP DATABASE") {
			return errors.New("refused")
		}
		return nil
	}
	if err := f.st.RetirePreview(a.ID, "closed"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.DropPreview(ctx, a.ID); err == nil || f.r.Connected(srv, "net-a") != "" {
		t.Fatalf("stuck: %v, still connected as %q", err, f.r.Connected(srv, "net-a"))
	}
	if err := f.st.RetirePreview(b.ID, "closed"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.DropPreview(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	vols, _ := f.r.VolumeNames(ctx)
	if pds, _ := f.st.PreviewDatabases(""); len(pds) != 0 || f.r.State(srv) != "gone" || strings.Contains(strings.Join(vols, " "), srv) {
		t.Fatalf("left: %+v, %v", pds, vols)
	}
}

// The server and the previews go by one state of the disk: stopped under the
// floor, back only once previews may start too, whoever asks, and in between
// one that runs is not stopped.
func TestServerAndPreviewsAgreeOnTheDisk(t *testing.T) {
	f := setup(t)
	db := f.create(t, "main", store.Postgres)
	a := f.preview(t, f.p, "a", false)
	free := uint64(50 << 30)
	f.m.Free = func(string) (uint64, error) { return free, nil }
	d := &deploy.Deployer{DiskFree: f.m.FreeDisk}
	f.m.DiskLow = d.DiskLow
	if _, err := f.ready(a, db); err != nil {
		t.Fatal(err)
	}
	srv, now := f.server(t), time.Now()
	f.m.clock = func() time.Time { return now }
	starts := func() int { return f.r.Starts() }
	look := func(gb float64, want string) {
		t.Helper()
		free = uint64(gb * (1 << 30))
		now = now.Add(5 * time.Hour) // past every wait
		d.DiskLow()                  // the look every second
		f.m.CheckServers()
		f.m.Wait()
		f.m.ReviveServers()
		f.m.Wait()
		if got := f.r.State(srv); got != want {
			t.Fatalf("%.1f GiB free: %s, want %s", gb, got, want)
		}
	}
	look(5.5, "running")
	// It was never low, so previews start, and so does their server.
	if err := f.r.Halt(context.Background(), srv, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ready(a, db); err != nil || f.r.State(srv) != "running" {
		t.Fatalf("refused on a box that was never low: %v", err)
	}
	look(4.9, "stopped")
	before := starts()
	for _, gb := range []float64{5.1, 5.9, 4.8, 5.9} {
		look(gb, "stopped")
		if _, err := f.ready(a, db); err == nil || !strings.Contains(err.Error(), "disk") {
			t.Fatalf("a push with %.1f GiB free: %v", gb, err)
		}
	}
	if starts() != before {
		t.Fatalf("%d starts while previews wait", starts()-before)
	}
	look(6.1, "running")
	look(5.5, "running")

	// Closing a preview starts it all the same: that is what frees the space.
	look(4.9, "stopped")
	before = starts()
	if err := f.st.RetirePreview(a.ID, "closed"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.DropPreview(context.Background(), a.ID); err != nil {
		t.Fatal(err)
	}
	if left, _ := f.st.PreviewServers(); len(left) != 0 {
		t.Fatalf("left behind: %+v (%d starts)", left, starts()-before)
	}
}
