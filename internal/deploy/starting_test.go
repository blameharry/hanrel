package deploy

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/store"
)

// While production is restored a live host never answers 404, and one slow app
// keeps neither the others nor unknown hosts waiting for their answer.
func TestSlowRestoreNeverSays404(t *testing.T) {
	e := setup(t)
	deployOK(t, e)
	p, err := e.d.Store.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "slow", RepoURL: "https://example.com/slow.git"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.Deploy(context.Background(), p.ID, "main"); err != nil {
		t.Fatal(err)
	}
	slow := Host(p, "example.test")
	e.d.Router = proxy.NewRouter()
	e.d.Router.Starting()
	want := func(when, host string, code int) {
		t.Helper()
		if got, body := fetch(e.d.Router, host); got != code {
			t.Errorf("%s: %s answers %d %q, want %d", when, host, got, body, code)
		}
	}
	want("before the restore", slow, http.StatusServiceUnavailable)
	want("before the restore", "nobody.example.test", http.StatusServiceUnavailable)

	waiting, goOn := make(chan struct{}), make(chan struct{})
	e.r.SetHealth(func(_ context.Context, name string) error {
		if strings.HasPrefix(name, "hanrel-slow-") {
			close(waiting)
			<-goOn
		}
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- e.d.Restore(context.Background()) }()
	<-waiting
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if code, _ := fetch(e.d.Router, e.host); code == http.StatusOK {
			break
		} else if code != http.StatusServiceUnavailable || time.Now().After(end) {
			t.Fatalf("the other app answers %d", code)
		}
	}
	want("while it is slow", slow, http.StatusServiceUnavailable)
	want("while it is slow", "nobody.example.test", http.StatusNotFound)
	close(goOn)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	want("after the restore", slow, http.StatusOK)
}
