package deploy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

func (e env) service(t *testing.T, name string, c store.ServiceConfig) store.Service {
	t.Helper()
	svc, err := e.d.Store.CreateService(store.Service{ProjectID: e.p.ID, Name: name, Type: store.TypeWeb, Config: c})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func (e env) deployService(t *testing.T, svc store.Service) store.Deploy {
	t.Helper()
	dep, err := e.d.PrepareService(svc, "main")
	if err == nil {
		dep, err = e.d.Execute(context.Background(), dep)
	}
	if err != nil {
		t.Fatal(err)
	}
	return dep
}

// Two services of a project have their own hosts, live deploys and images.
func TestServicesDeployIndependently(t *testing.T) {
	e := setup(t)
	web := deployOK(t, e)
	api := e.service(t, "api", store.ServiceConfig{Port: 4000})
	a1 := e.deployService(t, api)
	if got := served(t, e.d.Router, e.host); got != containerName(web) {
		t.Fatalf("primary serves %q", got)
	}
	if got := served(t, e.d.Router, "app-api.example.test"); got != containerName(a1) {
		t.Fatalf("api serves %q", got)
	}
	a2 := e.deployService(t, api)
	if got := served(t, e.d.Router, "app-api.example.test"); got != containerName(a2) {
		t.Fatalf("api serves %q after its second deploy", got)
	}
	if status(t, e, web.ID).Status != "live" || status(t, e, a1.ID).Status != "superseded" || len(e.r.Running()) != 2 {
		t.Fatalf("web %s, a1 %s, %d running", status(t, e, web.ID).Status, status(t, e, a1.ID).Status, len(e.r.Running()))
	}
	// Both come back after a restart, each on its own host.
	for _, id := range e.r.Running() {
		e.r.Kill(id)
	}
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if served(t, e.d.Router, e.host) != containerName(web) || served(t, e.d.Router, "app-api.example.test") != containerName(a2) {
		t.Fatal("restore did not route both services")
	}
}

// A deploy runs, restores and rolls back with the config it was made with.
func TestDeployKeepsItsConfig(t *testing.T) {
	e := setup(t)
	old := store.ServiceConfig{Port: 4000, Command: []string{"old"}, CPUMillis: 250, MemoryMB: 128, PIDs: 64}
	api := e.service(t, "api", old)
	d1 := e.deployService(t, api)
	last := func() runtime.RunSpec { s := e.r.Specs(); return s[len(s)-1] }
	check := func(when string) {
		t.Helper()
		s := last()
		if s.Port != 4000 || !slices.Equal(s.Entrypoint, []string{"old"}) || *s.Limits != (runtime.Limits{NanoCPUs: 250e6, MemoryBytes: 128 << 20, PIDs: 64}) {
			t.Fatalf("%s: spec = %+v limits %+v", when, s, s.Limits)
		}
	}
	check("deploy")
	if err := e.d.Store.SetServiceConfig(api.ID, store.ServiceConfig{Port: 5000}); err != nil {
		t.Fatal(err)
	}
	e.r.Kill(e.r.Running()[0])
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	check("restore")
	api, _ = e.d.Store.GetService(e.p.ID, "api")
	e.deployService(t, api)
	if s := last(); s.Port != 5000 || len(s.Entrypoint) != 0 || *s.Limits != runtime.DefaultLimits {
		t.Fatalf("new deploy: spec = %+v", s)
	}
	if _, err := e.d.Rollback(context.Background(), d1.ID); err != nil {
		t.Fatal(err)
	}
	check("rollback")
}

func TestDeleteService(t *testing.T) {
	e := setup(t)
	web := deployOK(t, e)
	api := e.service(t, "api", store.ServiceConfig{})
	dep := e.deployService(t, api)
	queued, err := e.d.PrepareService(api, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.d.DeleteService(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	if served(t, e.d.Router, "app-api.example.test") != "" || len(e.r.Running()) != 1 || !slices.Contains(e.r.RemovedImages(), dep.Image) {
		t.Fatalf("leftovers: %d running, removed %v", len(e.r.Running()), e.r.RemovedImages())
	}
	if served(t, e.d.Router, e.host) != containerName(web) {
		t.Fatal("the primary service went with it")
	}
	if _, err := e.d.Execute(context.Background(), queued); err == nil || !strings.Contains(err.Error(), ErrServiceDeleted.Error()) {
		t.Fatalf("a queued deploy of a deleted service: %v", err)
	}
	if _, err := e.d.PrepareRollback(dep.ID); !errors.Is(err, ErrImagePruned) && !errors.Is(err, ErrServiceDeleted) {
		t.Fatalf("rollback: %v", err)
	}
	if err := e.d.Restore(context.Background()); err != nil || len(e.r.Running()) != 1 {
		t.Fatalf("restore: %v, %d running", err, len(e.r.Running()))
	}
}

// Deleting a service cancels its running build, which never goes live.
func TestDeleteServiceDuringBuild(t *testing.T) {
	e := setup(t)
	api := e.service(t, "api", store.ServiceConfig{})
	e.b.Block = make(chan struct{})
	dep, err := e.d.PrepareService(api, "main")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := e.d.Execute(context.Background(), dep); done <- err }()
	for len(e.b.Requests()) == 0 {
		time.Sleep(time.Millisecond)
	}
	if err := e.d.DeleteService(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), ErrServiceDeleted.Error()) {
		t.Fatalf("build of a deleted service: %v", err)
	}
	if got := status(t, e, dep.ID); got.Status != "failed" || len(e.r.Running()) != 0 {
		t.Fatalf("deploy = %+v", got)
	}
}

// Another team cannot take a deleted service's host until its last deploy has
// ended and its route is gone, so neither ever serves or unroutes the other.
func TestDeleteServiceHoldsHost(t *testing.T) {
	e := setup(t)
	api := e.service(t, "api", store.ServiceConfig{})
	e.b.Block, e.b.Uncancellable = make(chan struct{}), true // a build that finishes as it is cancelled
	dep, err := e.d.PrepareService(api, "main")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _, _ = e.d.Execute(context.Background(), dep); close(done) }()
	for len(e.b.Requests()) == 0 {
		time.Sleep(time.Millisecond)
	}
	deleted := make(chan error, 1)
	go func() { deleted <- e.d.DeleteService(context.Background(), api) }()
	for {
		if _, err := e.d.Store.GetService(e.p.ID, "api"); errors.Is(err, store.ErrNotFound) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	claim := func() (store.Project, error) {
		return e.d.Store.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "app-api", RepoURL: "https://example.com/b.git"})
	}
	if _, err := claim(); !errors.Is(err, store.ErrHostTaken) {
		t.Fatalf("claimed the host during the delete: %v", err)
	}
	close(e.b.Block)
	<-done
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	b, err := claim()
	if err != nil {
		t.Fatalf("the host after the delete: %v", err)
	}
	e.b.Block = nil
	live, err := e.d.Deploy(context.Background(), b.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	if got := served(t, e.d.Router, "app-api.example.test"); got != "hanrel-app-api-"+live.ID {
		t.Fatalf("the new owner's host serves %q", got)
	}
}

// A delete that was cut off is finished by the next start.
func TestDeleteServiceResumes(t *testing.T) {
	e := setup(t)
	api := e.service(t, "api", store.ServiceConfig{})
	dep := e.deployService(t, api)
	if err := e.d.Store.MarkServiceDeleting(api.ID); err != nil { // and then a crash
		t.Fatal(err)
	}
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(e.r.Running()) != 0 || e.d.Router.Has("app-api.example.test") || !slices.Contains(e.r.RemovedImages(), dep.Image) {
		t.Fatalf("%d running, removed %v", len(e.r.Running()), e.r.RemovedImages())
	}
	if left, err := e.d.Store.DeletingServices(); err != nil || len(left) != 0 {
		t.Fatalf("left = %+v %v", left, err)
	}
}
