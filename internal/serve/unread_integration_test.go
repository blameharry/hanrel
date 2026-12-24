//go:build integration

package serve

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"os"
	"path/filepath"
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
