//go:build integration

package serve

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

// A start that cannot read what is live ends with an error and never says that
// it is ready, so that an update goes back. An app that does not come back is no
// reason for either.
func TestUnreadableDatabaseStopsServe(t *testing.T) {
	for _, broken := range []bool{true, false} {
		dir := t.TempDir()
		path := filepath.Join(dir, "hanrel.db")
		st, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		p, err := st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "unread", RepoURL: "https://example.com/x.git"})
		if err == nil {
			_, err = st.CreateDeploy(store.Deploy{ProjectID: p.ID, Ref: "main", Image: "hanrel-test-no-such-image", Status: "live"})
		}
		if err = errors.Join(err, st.Close()); err != nil {
			t.Fatal(err)
		}
		if broken {
			db, err := sql.Open("sqlite", path)
			if err == nil {
				_, err = db.Exec(`UPDATE deploys SET config = 'not JSON'`)
				err = errors.Join(err, db.Close())
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		sockDir, err := os.MkdirTemp("/tmp", "hn") // a unix socket path has about 100 bytes
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(sockDir) }()
		sock := filepath.Join(sockDir, "s")
		systemd, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = systemd.Close() }()
		t.Setenv("NOTIFY_SOCKET", sock)
		ready := func(d time.Duration) bool {
			_ = systemd.SetReadDeadline(time.Now().Add(d))
			n, err := systemd.Read(make([]byte, 64))
			return err == nil && n > 0
		}
		listen := func() net.Listener {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			return ln
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, Options{DataDir: dir, BaseDomain: "localtest", AllowRootful: true, HTTPListener: listen(), APIListener: listen()})
		}()
		if !broken {
			if !ready(30 * time.Second) {
				t.Error("one app without its image: serve is not ready")
			}
			cancel()
			if err := <-done; err != nil {
				t.Errorf("one app without its image: %v", err)
			}
			continue
		}
		select {
		case err := <-done:
			if !errors.Is(err, deploy.ErrHostsUnread) {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(60 * time.Second):
			t.Fatal("serve goes on without a database it can read")
		}
		if ready(100 * time.Millisecond) {
			t.Error("it said that it is ready")
		}
	}
}

// Real versions of hanrel, one after the other on one data directory: the second
// brings back an app that answered under the first, but does not any more.
func TestUpdateWithoutAnyAppIsNotReady(t *testing.T) {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	id := hex.EncodeToString(b)
	name, img := "app"+id, "hanrel-test-update:"+id
	good := "FROM " + slowBase + "\n"
	docker(t, good, "build", "-q", "-t", img, "-")
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: name, RepoURL: "https://example.com/x.git", Port: 8080})
	var dep store.Deploy
	if err == nil {
		dep, err = st.CreateDeploy(store.Deploy{ProjectID: p.ID, Ref: "main", Image: img, Status: "live"})
	}
	if err = errors.Join(err, st.Close()); err != nil {
		t.Fatal(err)
	}
	container := "hanrel-" + name + "-" + dep.ID
	t.Cleanup(func() {
		for _, args := range [][]string{{"rm", "-f", container}, {"network", "rm", "hanrel-" + name}, {"rmi", img}} {
			_ = exec.Command("docker", args...).Run() //nolint:gosec // G204: fixed binary, args built from a random hex id
		}
	})
	// run starts version until it is ready, stops it then, and returns its error.
	run := func(version string) (ready bool, err error) {
		t.Helper()
		sockDir, err := os.MkdirTemp("/tmp", "hn")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(sockDir) }()
		sock := filepath.Join(sockDir, "s")
		systemd, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = systemd.Close() }()
		t.Setenv("NOTIFY_SOCKET", sock)
		httpLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		apiLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		notified := make(chan bool, 1)
		go func() {
			_ = systemd.SetReadDeadline(time.Now().Add(90 * time.Second))
			n, err := systemd.Read(make([]byte, 64))
			notified <- err == nil && n > 0
			cancel()
		}()
		err = Run(ctx, Options{DataDir: dir, BaseDomain: "localtest", Version: version, AllowRootful: true, HTTPListener: httpLn, APIListener: apiLn})
		_ = systemd.SetReadDeadline(time.Now())
		return <-notified, err
	}
	was := afterProduction
	afterProduction = deploy.Window{Every: 500 * time.Millisecond, For: 3 * time.Second, Most: 6 * time.Second}
	defer func() { afterProduction = was }()
	broken := good + "CMD [\"false\"]\n"
	swap := func(dockerfile string) { // the app as the next start finds it
		docker(t, "", "rm", "-f", container)
		docker(t, dockerfile, "build", "-q", "-t", img, "-")
	}
	if ready, err := run("v1"); !ready || err != nil {
		t.Fatalf("v1: ready %v, %v", ready, err)
	}
	swap(broken)
	if ready, err := run("v2"); ready || err == nil || !strings.Contains(err.Error(), "none of the apps that answered before it does: "+name) {
		t.Errorf("v2 brings no app up: ready %v, %v", ready, err)
	}
	// hanrel update would be back at v1 by now. If it was killed, systemd starts v2
	// again, and the box must not stay without its API.
	if ready, err := run("v2"); !ready || err != nil {
		t.Errorf("v2, started again by systemd: ready %v, %v", ready, err)
	}
	// v1 again, as after a revert, with the app still broken; now it is known.
	if ready, err := run("v1"); !ready || err != nil {
		t.Errorf("back to v1: ready %v, %v", ready, err)
	}
	if ready, err := run("v3"); !ready || err != nil {
		t.Errorf("v3, the app was broken before: ready %v, %v", ready, err)
	}
}
