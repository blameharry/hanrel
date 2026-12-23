//go:build integration

package serve

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

// What the audit saw after an older hanrel.db was put back: the app of a
// project made again under the same name shared its network and service name
// with the old one's container. The old container and database go, their
// volumes stay, are listed with project and size, and outlive the sweep.
func TestRestoredDatabase(t *testing.T) {
	ctx := context.Background()
	rt, err := runtime.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	id := hex.EncodeToString(b)
	rt.Install = "test" + id // this test's own: no other's container on this daemon is touched
	project := "late" + id[:8]
	network, disk, dbVolume := "hanrel-"+project, "hanrel-disk-s_"+id, "hanrel-db_"+id
	t.Cleanup(func() {
		out, _ := exec.Command("docker", "ps", "-aq", "--filter", "label=hanrel.install="+rt.Install).Output() //nolint:gosec // G204: a random hex id
		for _, c := range strings.Fields(string(out)) {
			_ = exec.Command("docker", "rm", "-f", c).Run() //nolint:gosec // G204: IDs docker printed
		}
		out, _ = exec.Command("docker", "volume", "ls", "-q", "--filter", "label=hanrel.install="+rt.Install).Output() //nolint:gosec // G204: a random hex id
		for _, v := range strings.Fields(string(out)) {
			_ = exec.Command("docker", "volume", "rm", v).Run() //nolint:gosec // G204: names docker printed
		}
		_ = exec.Command("docker", "network", "rm", network).Run() //nolint:gosec // G204: a random hex id
	})
	docker(t, "", "pull", "-q", slowBase)

	st := testStore(t)
	if err := rt.EnsureNetwork(ctx, network); err != nil {
		t.Fatal(err)
	}
	run := func(dep, svc string, v *runtime.Volume) runtime.Container {
		t.Helper()
		c, err := rt.Run(ctx, runtime.RunSpec{Name: "hanrel-" + project + "-" + dep, Image: slowBase, Network: network, Port: 8080, Aliases: []string{"web"},
			Labels: map[string]string{"hanrel.deploy": dep, "hanrel.service": svc}, Volume: v, Project: project, StopGrace: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	run("d_"+id, "s_"+id, &runtime.Volume{Name: disk, Path: "/data"})
	if err := rt.StartDatabase(ctx, runtime.DatabaseSpec{Name: "hanrel-db_" + id, Image: slowBase, User: "101:101", Entrypoint: []string{"sleep", "300"}, Network: network, Alias: "main",
		Volume: runtime.Volume{Name: dbVolume, Path: "/data"}, NewVolume: true, Project: project, Limits: runtime.DefaultLimits, StopGrace: time.Second}); err != nil {
		t.Fatal(err)
	}
	// The same name again, in the database this time.
	p, err := st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: project, RepoURL: "https://example.com/a.git"})
	if err != nil {
		t.Fatal(err)
	}
	dep, err := st.CreateDeploy(store.Deploy{ProjectID: p.ID, Ref: "main", Status: "live"})
	if err != nil {
		t.Fatal(err)
	}
	dep.ContainerID = run(dep.ID, dep.ServiceID, nil).ID
	if err := st.UpdateDeploy(dep); err != nil {
		t.Fatal(err)
	}
	ours := func() (out []string) {
		all, err := rt.Containers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range all {
			if c.Labels[runtime.InstallLabel] == rt.Install {
				if !slices.Contains(c.Networks, network) {
					t.Errorf("%s is on %v", c.Name, c.Networks)
				}
				out = append(out, c.Name)
			}
		}
		return out
	}
	if got := ours(); len(got) != 3 {
		t.Fatalf("before: %v", got)
	}

	// An empty database first: refused, nothing stopped.
	opts := orphanOptions{install: rt.Install, dataDir: "/data"}
	if err := evictOrphans(ctx, testStore(t), rt, opts); err == nil || len(ours()) != 3 {
		t.Fatalf("empty database: %v, left %v", err, ours())
	}
	if err := evictOrphans(ctx, st, rt, opts); err != nil {
		t.Fatal(err)
	}
	if got := ours(); len(got) != 1 || got[0] != "hanrel-"+project+"-"+dep.ID {
		t.Fatalf("after: %v", got)
	}
	rt.Spent = st.Spent
	if _, err := rt.Volumes(ctx); err != nil { // with its sweep
		t.Fatal(err)
	}
	ls, err := leftovers(ctx, st, rt, rt.Install)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, l := range ls {
		if l.Project == project {
			names = append(names, l.Volume)
			if l.SizeBytes == nil || l.CreatedAt.IsZero() {
				t.Errorf("%+v", l)
			}
		}
	}
	if !slices.Equal(names, []string{dbVolume, disk}) {
		t.Fatalf("left over: %v", names)
	}
}
