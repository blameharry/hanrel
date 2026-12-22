package serve

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/blameharry/hanrel/internal/api"
	"github.com/blameharry/hanrel/internal/store"
)

func TestRuntimeCheck(t *testing.T) {
	for _, c := range []struct {
		goos         string
		rootless     bool
		seccomp      string
		allowRootful bool
		wantErr      bool
		wantWarn     bool
	}{
		{"linux", true, "builtin", false, false, false},
		{"linux", true, "/etc/docker/seccomp.json", false, false, false},
		{"linux", false, "builtin", false, true, false},
		{"linux", true, "unconfined", false, true, false},
		{"linux", true, "", false, true, false},
		{"linux", false, "builtin", true, false, true},
		{"linux", true, "unconfined", true, false, true},
		{"darwin", false, "unconfined", false, false, true},
		{"darwin", true, "builtin", false, false, false},
	} {
		warn, err := runtimeCheck(c.goos, c.rootless, c.seccomp, c.allowRootful)
		if (err != nil) != c.wantErr || (warn != "") != c.wantWarn {
			t.Errorf("%+v: warn %q, err %v", c, warn, err)
		}
		if err != nil && !strings.Contains(err.Error(), "--allow-rootful") {
			t.Errorf("%+v: error does not name the override: %v", c, err)
		}
	}
}

// A new admin token is printed whenever no valid token is left.
func TestBootstrapToken(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	boot := func() string {
		t.Helper()
		var out bytes.Buffer
		if err := bootstrapToken(st, &out); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(out.String(), "\n")
		if len(lines) < 2 {
			return ""
		}
		return lines[1]
	}
	first := boot()
	tok, err := st.AuthToken(first)
	if err != nil || tok.TeamID != store.DefaultTeam || len(tok.Actions) != len(api.AllActions()) {
		t.Fatalf("first token = %+v, %v", tok, err)
	}
	if days := time.Until(tok.ExpiresAt).Hours() / 24; days < 89 || days > 90 {
		t.Fatalf("expires in %.1f days", days)
	}
	if again := boot(); again != "" {
		t.Fatalf("printed a second token while one is valid: %q", again)
	}
	if err := st.RevokeToken(store.DefaultTeam, "", tok.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: api.AllActions(), ExpiresAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	next := boot()
	if _, err := st.AuthToken(next); err != nil || next == first {
		t.Fatalf("no recovery token after revoke and expiry: %q %v", next, err)
	}
}

// A lost master.key is never silently replaced while sealed data exists.
func TestMissingKeyWithSealedData(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "app", RepoURL: "https://example.com/a.git"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetEnv(p.ID, store.EnvProduction, "K", []byte("sealed under the lost key")); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Run must fail on the key before it reaches Docker
	err = Run(ctx, Options{DataDir: dir, BaseDomain: "example.test"}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "master.key missing") || !strings.Contains(err.Error(), "restore it from backup") {
		t.Fatalf("Run = %v, want a missing master.key error", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "master.key")); !os.IsNotExist(err) {
		t.Fatalf("a new master.key was created: %v", err)
	}

	// A store without sealed data gets a fresh key.
	fresh := t.TempDir()
	st2, err := store.Open(filepath.Join(fresh, "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	if key, err := loadKey(st2, filepath.Join(fresh, "master.key")); err != nil || len(key) != 32 {
		t.Fatalf("fresh key: %d bytes, %v", len(key), err)
	}
}

func TestEgressModes(t *testing.T) {
	for _, c := range []struct {
		goos                   string
		rootless, allowRootful bool
		required               bool
	}{
		{"linux", true, false, true},
		{"linux", true, true, true}, // the rootless CI job runs serve with AllowRootful
		{"linux", false, true, false},
		{"darwin", false, false, false},
		{"darwin", true, false, false},
	} {
		required, warn := egressMode(c.goos, c.rootless, c.allowRootful)
		if required != c.required || (warn == "") != c.required {
			t.Errorf("%+v: required %v, warning %q", c, required, warn)
		}
		if !required && !strings.Contains(warn, "egress policy is not enforced") {
			t.Errorf("%+v: warning %q", c, warn)
		}
	}
}

// One project's failing network inspect skips only its bridge; a missing
// network is skipped quietly; each inspect gets its own deadline.
func TestOptInBridges(t *testing.T) {
	ps := []store.Project{{Name: "ok"}, {Name: "gone"}, {Name: "broken"}, {Name: "ok2"}}
	bridge := func(ctx context.Context, network string) (string, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Errorf("%s: inspect without a deadline", network)
		}
		switch network {
		case "hanrel-gone":
			return "", cerrdefs.ErrNotFound
		case "hanrel-broken":
			return "", errors.New("daemon error")
		}
		return "br-" + network, nil
	}
	got := optInBridges(context.Background(), ps, bridge)
	if want := []string{"br-hanrel-ok", "br-hanrel-ok2"}; !slices.Equal(got, want) {
		t.Fatalf("bridges %v, want %v", got, want)
	}
}

func TestEgressResync(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := make(chan struct{}, 10)
	done := make(chan struct{})
	go func() {
		egressResync(ctx, func(context.Context) error { calls <- struct{}{}; return errors.New("not loaded") }, time.Millisecond)
		close(done)
	}()
	for range 3 {
		<-calls // keeps going after a failed sync
	}
	cancel()
	<-done
}

func TestPollFlagMinimum(t *testing.T) {
	for _, c := range []struct {
		poll     bool
		interval time.Duration
		want     time.Duration
		wantErr  bool
	}{
		{false, 0, 0, false},
		{false, 30 * time.Second, 0, true},
		{true, 0, 30 * time.Second, false},
		{true, 10 * time.Second, 10 * time.Second, false},
		{true, 90 * time.Second, 90 * time.Second, false},
		{true, time.Second, 0, true},
		{true, 9 * time.Second, 0, true},
	} {
		got, err := pollInterval(c.poll, c.interval)
		if got != c.want || (err != nil) != c.wantErr {
			t.Errorf("pollInterval(%v, %s) = %s %v", c.poll, c.interval, got, err)
		}
	}
	// serve refuses --github-poll-interval 1s before touching the data dir.
	dir := filepath.Join(t.TempDir(), "data")
	err := Run(context.Background(), Options{DataDir: dir, GitHubPoll: true, GitHubPollInterval: time.Second}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "minimum") {
		t.Fatalf("Run with a 1s poll interval = %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("data dir created: %v", err)
	}
}
