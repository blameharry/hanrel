package serve

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

type fakeDocker struct {
	mu      sync.Mutex
	found   []runtime.Found
	evicted []string
	volumes map[string]runtime.VolumeInfo
	sized   int
}

func (f *fakeDocker) Containers(context.Context) ([]runtime.Found, error) { return f.found, nil }

func (f *fakeDocker) Evict(_ context.Context, c runtime.Found) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.evicted = append(f.evicted, c.Name)
	return nil
}

func (f *fakeDocker) VolumeNames(context.Context) ([]string, error) {
	var out []string
	for n := range f.volumes {
		out = append(out, n)
	}
	return out, nil
}

func (f *fakeDocker) VolumeInfos(context.Context) (map[string]runtime.VolumeInfo, error) {
	f.sized++
	return f.volumes, nil
}

const gone = "_0123456789abcdef01234567" // an ID no row has

func testStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// app records a project with one live deploy, and returns its container.
func app(t *testing.T, st *store.Store, name string) (store.Project, runtime.Found) {
	t.Helper()
	p, err := st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: name, RepoURL: "https://example.com/a.git"})
	if err != nil {
		t.Fatal(err)
	}
	dep, err := st.CreateDeploy(store.Deploy{ProjectID: p.ID, Ref: "main", Status: "live", ContainerID: "c-" + name})
	if err != nil {
		t.Fatal(err)
	}
	return p, runtime.Found{ID: "c-" + name, Name: "hanrel-" + name + "-" + dep.ID, Labels: map[string]string{"hanrel": "1", "hanrel.deploy": dep.ID, "hanrel.install": "me"}}
}

// labelled is a container; kv is one more label, as its key and value.
func labelled(name, install string, kv ...string) runtime.Found {
	l := map[string]string{"hanrel": "1"}
	if install != "" {
		l["hanrel.install"] = install
	}
	if len(kv) == 2 {
		l[kv[0]] = kv[1]
	}
	return runtime.Found{ID: "c" + name, Name: name, Labels: l}
}

func TestEvictOrphans(t *testing.T) {
	st := testStore(t)
	p, live := app(t, st, "shop")
	// The row is older than the container, which was replaced since: it is the app.
	_, moved := app(t, st, "moved")
	moved.ID = "another"
	of := func(status, containerID string) runtime.Found {
		t.Helper()
		dep, err := st.CreateDeploy(store.Deploy{ProjectID: p.ID, Ref: "main", Status: status, ContainerID: containerID})
		if err != nil {
			t.Fatal(err)
		}
		return runtime.Found{ID: "c-of", Name: "hanrel-shop-" + dep.ID, Labels: map[string]string{"hanrel": "1", "hanrel.deploy": dep.ID, "hanrel.install": "me"}}
	}
	seed := live
	seed.ID, seed.Name = "c-seed", live.Name+"-seed"
	keep := []runtime.Found{
		live, moved,
		of("superseded", "c-of"), // Restore stops it
		labelled("hanrel-bk-default", "me", "hanrel.builder", "team"),
		labelled("hanrel-bkp-"+p.ID, "me", "hanrel.builder", "preview"),
		labelled("hanrel-bkf-x", "me", "hanrel.builder", "fork"),
		labelled("brave_curie", "me", "hanrel.role", "helper"),
		labelled("brave_bose", "me", "hanrel.role", "once"),
	}
	orphans := []runtime.Found{
		seed, of("superseded", ""),
		// Cut off by a restart, or live by the time the copy was put back: Restore
		// would take its scratch volumes with it.
		of("starting", "c-of"), of("building", ""),
		labelled("hanrel-late-d"+gone, "me", "hanrel.deploy", "d"+gone),
		labelled("hanrel-late-d"+gone+"-seed", "me", "hanrel.deploy", "d"+gone),
		labelled("hanrel-shop-r"+gone, "me", "hanrel.run", "r"+gone),
		labelled("hanrel-db"+gone, "me", "hanrel.role", "database"),
		labelled("hanrel-db"+gone+"-load", "me", "hanrel.role", "database"),
		labelled("hanrel-pd"+gone, "me", "hanrel.role", "database"),
		labelled("hanrel-ps"+gone, "me", "hanrel.role", "database"),
		labelled("hanrel-bk-tm"+gone, "me", "hanrel.builder", "team"),
		labelled("hanrel-bkp-p"+gone, "me", "hanrel.builder", "preview"),
	}
	old := labelled("hanrel-old-d"+gone, "") // made before containers had the label
	other := labelled("hanrel-theirs-d"+gone, "them")
	want := func(cs ...runtime.Found) []string {
		var out []string
		for _, c := range cs {
			out = append(out, c.Name)
		}
		slices.Sort(out)
		return out
	}
	for name, c := range map[string]struct {
		opts orphanOptions
		want []string
	}{
		"an installed box":     {orphanOptions{install: "me", dedicated: true}, want(append(slices.Clone(orphans), old)...)},
		"a shared daemon":      {orphanOptions{install: "me"}, want(orphans...)},
		"told to go on anyway": {orphanOptions{install: "me", dedicated: true, all: true}, want(append(slices.Clone(orphans), old, other)...)},
	} {
		rt := &fakeDocker{found: slices.Concat(keep, orphans, []runtime.Found{old, other})}
		if err := evictOrphans(context.Background(), st, rt, c.opts); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if slices.Sort(rt.evicted); !slices.Equal(rt.evicted, c.want) {
			t.Errorf("%s: evicted\n%v, want\n%v", name, rt.evicted, c.want)
		}
	}
	if dep, err := st.GetDeploy(moved.Labels["hanrel.deploy"]); err != nil || dep.ContainerID != "another" {
		t.Errorf("the live deploy names %q, %v", dep.ContainerID, err)
	}
}

// A database whose projects were all deleted is not an empty one: what a
// deletion left behind goes, and hanrel starts.
func TestNoProjectsLeft(t *testing.T) {
	st := testStore(t)
	left := []runtime.Found{labelled("hanrel-shop-d"+gone, "me"), labelled("hanrel-bkp-p"+gone, "me", "hanrel.builder", "preview")}
	opts := orphanOptions{install: "me", dataDir: "/data", dedicated: true}
	if err := evictOrphans(context.Background(), st, &fakeDocker{found: left}, opts); err == nil {
		t.Fatal("a database that never had a project was taken")
	}
	if err := st.Audit(store.AuditEntry{TeamID: store.DefaultTeam, Actor: "u", Action: "projects:create", Target: "shop"}); err != nil {
		t.Fatal(err)
	}
	rt := &fakeDocker{found: left}
	if err := evictOrphans(context.Background(), st, rt, opts); err != nil || len(rt.evicted) != 2 {
		t.Fatalf("%v, evicted %v", err, rt.evicted)
	}
	// Another hanrel's data directory with a history is still refused.
	opts.install = "other"
	if err := evictOrphans(context.Background(), st, &fakeDocker{found: left}, opts); err == nil {
		t.Fatal("a foreign database was taken")
	}
}

// An empty or foreign database never stops the apps of the box.
func TestWrongDatabaseStopsNothing(t *testing.T) {
	apps := func(install string) (out []runtime.Found) {
		for _, n := range "abcdefg" {
			out = append(out, labelled("hanrel-"+string(n)+"-d"+gone, install))
		}
		return out
	}
	empty, other := testStore(t), testStore(t)
	app(t, other, "elsewhere")
	for name, c := range map[string]struct {
		st        *store.Store
		install   string
		dedicated bool
		refused   bool
	}{
		"deleted database, same key":       {empty, "me", true, true},
		"deleted database, shared daemon":  {empty, "me", false, true},
		"new data directory":               {empty, "them", true, true},
		"another hanrel's data directory":  {other, "them", true, true},
		"the same, containers unlabelled":  {other, "", true, true},
		"new hanrel on a shared daemon":    {empty, "them", false, false},
		"second hanrel on a shared daemon": {other, "", false, false},
	} {
		opts := orphanOptions{install: "me", dataDir: "/data", dedicated: c.dedicated}
		rt := &fakeDocker{found: apps(c.install)}
		err := evictOrphans(context.Background(), c.st, rt, opts)
		if (err != nil) != c.refused || len(rt.evicted) != 0 {
			t.Errorf("%s: %v, evicted %v", name, err, rt.evicted)
		}
		if c.refused {
			for _, s := range []string{"/data", "--remove-unknown-containers", "Nothing was stopped", "7 hanrel containers", "and 2 more"} {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("%s: %v does not say %q", name, err, s)
				}
			}
		}
		opts.all = true
		if err := evictOrphans(context.Background(), c.st, rt, opts); err != nil || len(rt.evicted) != 7 {
			t.Errorf("%s, told to go on: %v, evicted %v", name, err, rt.evicted)
		}
	}
	// A restored database with projects goes on although none of its own
	// containers is left, as when its one app was deployed again since.
	rt := &fakeDocker{found: apps("me")}
	if err := evictOrphans(context.Background(), other, rt, orphanOptions{install: "me", dedicated: true}); err != nil || len(rt.evicted) != 7 {
		t.Errorf("restored database: %v, evicted %v", err, rt.evicted)
	}
}

func TestLeftovers(t *testing.T) {
	st := testStore(t)
	p, live := app(t, st, "shop")
	svc, err := st.PrimaryService(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	d := &fakeDocker{volumes: map[string]runtime.VolumeInfo{
		"hanrel-disk-" + svc.ID: {Install: "me"}, live.Name + "-v0": {Install: "me"}, "hanrel-bk-default-state": {Install: "me"},
	}}
	if got, err := leftovers(context.Background(), st, d, "me"); err != nil || got == nil || len(got) != 0 || d.sized != 0 {
		t.Fatalf("nothing left over: %v %v, sized %d times", got, err, d.sized)
	}
	d.volumes["hanrel-db"+gone+"-0a1b2c3d"] = runtime.VolumeInfo{Install: "me", Project: "late", Size: 5 << 20}
	d.volumes["hanrel-disk-s"+gone] = runtime.VolumeInfo{Size: -1}
	d.volumes["hanrel-disk-"+svc.ID+"-pv"+gone] = runtime.VolumeInfo{Install: "me"}
	// A closed preview's disk, and the scratch volume of a deploy a restart cut
	// off: known, but nothing else will ever say that they are there.
	pv, err := st.EnsurePreview(store.Preview{ProjectID: p.ID, Branch: "x", Label: "shop-git-x"})
	if err != nil {
		t.Fatal(err)
	}
	d.volumes["hanrel-disk-"+svc.ID+"-"+pv.ID] = runtime.VolumeInfo{Install: "me"}
	cut, err := st.CreateDeploy(store.Deploy{ProjectID: p.ID, Ref: "main", Status: "failed", Error: store.Interrupted})
	if err != nil {
		t.Fatal(err)
	}
	cut.Status, cut.Error = "failed", store.Interrupted
	if err := st.UpdateDeploy(cut); err != nil {
		t.Fatal(err)
	}
	if got, err := leftovers(context.Background(), st, d, "me"); err != nil || len(got) != 3 {
		t.Fatalf("with an open preview: %+v %v", got, err)
	}
	if err := st.RetirePreview(pv.ID, "closed"); err != nil {
		t.Fatal(err)
	}
	d.volumes["hanrel-shop-"+cut.ID+"-v0"] = runtime.VolumeInfo{Install: "me"}
	if got, err := leftovers(context.Background(), st, d, "me"); err != nil || len(got) != 5 {
		t.Fatalf("closed and cut off: %+v %v", got, err)
	}
	delete(d.volumes, "hanrel-shop-"+cut.ID+"-v0")
	delete(d.volumes, "hanrel-disk-"+svc.ID+"-"+pv.ID)
	d.volumes["hanrel-ps"+gone] = runtime.VolumeInfo{Install: "them"}
	got, err := leftovers(context.Background(), st, d, "me")
	if err != nil || len(got) != 3 {
		t.Fatalf("%+v %v", got, err)
	}
	if l := got[0]; l.Volume != "hanrel-db"+gone+"-0a1b2c3d" || l.Project != "late" || l.SizeBytes == nil || *l.SizeBytes != 5<<20 {
		t.Errorf("%+v", l)
	}
	if got[1].Volume != "hanrel-disk-s"+gone && got[2].Volume != "hanrel-disk-s"+gone {
		t.Errorf("%+v", got)
	}
}
