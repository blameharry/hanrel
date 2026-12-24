package deploy

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/store"
)

// Every health check, whoever starts the container, asks for the host that the
// service's visitors ask for.
func TestHealthCheckAsksAsVisitor(t *testing.T) {
	e := setup(t)
	e.d.TLS = true
	want := func(what string, hosts ...string) {
		t.Helper()
		got := e.r.Asked()
		slices.Sort(got)
		if got = slices.Compact(got); !slices.Equal(got, hosts) {
			t.Errorf("%s: asked %q, want %q", what, got, hosts)
		}
	}
	dep, err := e.d.Deploy(context.Background(), e.p.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	want("deploy", "https://app.example.test")
	e.r.Kill(status(t, e, dep.ID).ContainerID)
	e.d.Reconcile(context.Background(), time.Now())
	want("reconcile", "https://app.example.test")
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	want("restore", "https://app.example.test")
	e.d.TLS = false
	if err := e.d.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	want("without TLS", "http://app.example.test")
	e.d.TLS = true

	d1, branch := e.preview(t, "a")
	want("preview", "https://"+branch)
	e.idle(6 * time.Minute)
	e.idle(time.Hour) // stopped, not only paused
	if served(t, e.d.Router, branch) != containerName(d1) {
		t.Fatal("did not wake")
	}
	want("wake", "https://"+branch)
	e.preview(t, "b")
	want("a push to it", "https://"+branch)
	if served(t, e.d.Router, pushHost(d1)) != containerName(d1) {
		t.Fatal("the replaced deploy did not wake")
	}
	want("a replaced deploy has only its own URL", "https://"+pushHost(d1))

	svc := e.typed(t, "api", store.TypePrivate, store.ServiceConfig{Port: 4000, HealthPath: "/healthz"})
	e.deployService(t, svc)
	want("private", "api:4000")
}
