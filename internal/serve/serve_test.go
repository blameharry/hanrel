package serve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/libdns/cloudflare"
	"github.com/libdns/libdns"

	"github.com/blameharry/hanrel/internal/egress"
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
	if err := st.SetEnv(primary(t, st, p.ID), store.EnvProduction, "K", []byte("sealed under the lost key")); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Run must fail on the key before it reaches Docker
	err = Run(ctx, Options{DataDir: dir, BaseDomain: "example.test"})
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
	err := Run(context.Background(), Options{DataDir: dir, GitHubPoll: true, GitHubPollInterval: time.Second})
	if err == nil || !strings.Contains(err.Error(), "minimum") {
		t.Fatalf("Run with a 1s poll interval = %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("data dir created: %v", err)
	}
}

// The store stays open unless everything that writes to it has finished.
func TestFinished(t *testing.T) {
	closed, open := make(chan struct{}), make(chan struct{})
	close(closed)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if !finished(ctx, closed, closed) {
		t.Error("everything had finished")
	}
	if finished(ctx, closed, open) {
		t.Error("one was still running")
	}
}

// The preview domain defaults to the base domain, must be a domain name and
// may not take the API's host.
func TestPreviewDomainFlag(t *testing.T) {
	for _, c := range []struct{ base, preview, want string }{
		{"ex.com", "", "ex.com"},
		{"ex.com", "ex.com", "ex.com"},
		{"ex.com", "ex-preview.net", "ex-preview.net"},
	} {
		if got, err := PreviewDomain(c.base, c.preview); err != nil || got != c.want {
			t.Errorf("%q, %q: %q, %v", c.base, c.preview, got, err)
		}
	}
	for _, bad := range []string{"api.ex.com", "API.ex.com", "Ex-Preview.net", "-x.net", "a..b", "a b.net", "a.net."} {
		if _, err := PreviewDomain("ex.com", bad); err == nil {
			t.Errorf("--preview-domain %q accepted", bad)
		}
	}
}

func TestWildcards(t *testing.T) {
	if w := wildcards("ex.com", "ex.com"); !slices.Equal(w, []string{"*.ex.com"}) {
		t.Fatalf("same domain: %v", w)
	}
	if w := wildcards("ex.com", "prev.net"); !slices.Equal(w, []string{"*.ex.com", "*.prev.net"}) {
		t.Fatalf("preview domain: %v", w)
	}
}

// The stored Cloudflare token reaches the provider and never an error.
func TestDNSProviderFromStore(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	key := make([]byte, 32)
	if p, tok, err := dnsProvider(st, key); p != nil || tok != "" || err != nil {
		t.Fatalf("no setting: %v %q %v", p, tok, err)
	}
	if err := st.SetSetting(key, store.SettingDNS, []byte(`{"provider":"cloudflare","token":"cf-secret-token"}`)); err != nil {
		t.Fatal(err)
	}
	p, tok, err := dnsProvider(st, key)
	if err != nil || tok != "cf-secret-token" {
		t.Fatalf("provider: %q %v", tok, err)
	}
	rd, ok := p.(redactDNS)
	if !ok {
		t.Fatalf("provider %T is not redacting", p)
	}
	if cf, ok := rd.p.(*cloudflare.Provider); !ok || cf.APIToken != "cf-secret-token" {
		t.Fatalf("inner provider %T", rd.p)
	}
	if err := st.SetSetting(key, store.SettingDNS, []byte(`{"provider":"route53","token":"x"}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := dnsProvider(st, key); err == nil {
		t.Fatal("unknown provider accepted")
	}
}

type leakyDNS struct{}

func (leakyDNS) AppendRecords(context.Context, string, []libdns.Record) ([]libdns.Record, error) {
	return nil, errors.New("401: bad token cf-secret-token")
}

func (leakyDNS) DeleteRecords(context.Context, string, []libdns.Record) ([]libdns.Record, error) {
	return nil, errors.New("cf-secret-token rejected")
}

func TestRedactDNSErrors(t *testing.T) {
	p := redactDNS{p: leakyDNS{}, token: "cf-secret-token"}
	_, err1 := p.AppendRecords(context.Background(), "ex.com.", nil)
	_, err2 := p.DeleteRecords(context.Background(), "ex.com.", nil)
	for _, err := range []error{err1, err2} {
		if err == nil || strings.Contains(err.Error(), "cf-secret-token") || !strings.Contains(err.Error(), "[redacted]") {
			t.Fatalf("err = %v", err)
		}
	}
	// An error without the token keeps its chain.
	_, err := redactDNS{p: canceledDNS{}, token: "cf-secret-token"}.AppendRecords(context.Background(), "ex.com.", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("chain lost: %v", err)
	}
}

type canceledDNS struct{}

func (canceledDNS) AppendRecords(context.Context, string, []libdns.Record) ([]libdns.Record, error) {
	return nil, fmt.Errorf("append: %w", context.Canceled)
}

func (canceledDNS) DeleteRecords(context.Context, string, []libdns.Record) ([]libdns.Record, error) {
	return nil, context.Canceled
}

func TestNetworkMode(t *testing.T) {
	pub := network(Options{BaseDomain: "ex.com", TLS: true, Version: "v1.2.3"}, "prev.net", true)
	if pub.Mode != "public" || pub.GitHub != "webhook" || pub.DNSProvider != "cloudflare" || !pub.TLS || pub.PreviewDomain != "prev.net" || pub.Version != "v1.2.3" {
		t.Fatalf("public = %+v", pub)
	}
	// Run turns GitHubPoll on for Internal before this is called.
	in := network(Options{BaseDomain: "ex.com", Internal: true, GitHubPoll: true}, "ex.com", false)
	if in.Mode != "internal" || in.GitHub != "poll" || in.DNSProvider != "" {
		t.Fatalf("internal = %+v", in)
	}
}

// The advice for a box without a provider must work on that box: an internal
// one has no API to call.
func TestNoDNSWarningNamesLocalCommand(t *testing.T) {
	for _, internal := range []bool{true, false} {
		if w := noDNSWarning(Options{DataDir: "/d", Internal: internal}); !strings.Contains(w, "dns set cloudflare --data /d") {
			t.Errorf("internal=%v: %s", internal, w)
		}
	}
}

func TestAppURL(t *testing.T) {
	for _, c := range []struct {
		tls         bool
		http, https string
		want        string
	}{
		{false, "127.0.0.1:8080", ":443", "http://web.test:8080"},
		{false, "[::]:80", ":443", "http://web.test"},
		{true, "[::]:80", ":443", "https://web.test"},
		{true, "[::]:80", "127.0.0.1:8443", "https://web.test:8443"},
	} {
		if got := appURL(c.tls, c.http, c.https)("web.test"); got != c.want {
			t.Errorf("%+v: %s", c, got)
		}
	}
}

// primary is the ID of a project's primary service.
func primary(t *testing.T, st *store.Store, projectID string) string {
	t.Helper()
	svc, err := st.PrimaryService(projectID)
	if err != nil {
		t.Fatal(err)
	}
	return svc.ID
}

// GET /api/network follows the checks, gives the repair for a lost floor,
// and never passes on the details of any other failure.
func TestEgressState(t *testing.T) {
	s := &egressState{status: "off"}
	var next error
	check := s.record(func(context.Context) error { return next })
	for _, c := range []struct {
		err            error
		status, detail string
	}{
		{nil, "enforced", ""},
		{fmt.Errorf("%w (10.1.2.3: x)", egress.ErrFloor), "failing", egress.ErrFloor.Error() + "; " + egress.FloorRepair},
		{fmt.Errorf("%w: /run/user/997", egress.ErrMissing), "failing", "the egress policy of builds and containers is not in place; see journalctl -u hanrel on the server"},
		{nil, "enforced", ""},
	} {
		next = c.err
		if err := check(context.Background()); !errors.Is(err, c.err) {
			t.Fatalf("the error is not passed on: %v", err)
		}
		if status, detail := s.get(); status != c.status || detail != c.detail {
			t.Errorf("after %v: %q %q", c.err, status, detail)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	next = context.Canceled
	_ = check(ctx)
	if status, _ := s.get(); status != "enforced" {
		t.Errorf("a cancelled check counted: %s", status)
	}
}
