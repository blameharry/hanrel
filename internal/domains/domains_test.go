package domains

import (
	"context"
	"errors"
	"maps"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

type fakeCerts struct {
	managed []string
	expires time.Time
	failed  string
}

func (f *fakeCerts) Certificate(context.Context, string) (time.Time, string) {
	return f.expires, f.failed
}

func (f *fakeCerts) ManageDNS(_ context.Context, h string) error {
	f.managed = append(f.managed, h)
	return nil
}

func (f *fakeCerts) Forget(h string) {
	f.managed = slices.DeleteFunc(f.managed, func(x string) bool { return x == h })
}

func fixture(t *testing.T) (m *Manager, r *proxy.Router, txt map[string][]string, a, b store.Project) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	team, err := st.CreateTeam("b")
	if err != nil {
		t.Fatal(err)
	}
	if a, err = st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: "alpha", RepoURL: "https://example.com/x.git"}); err != nil {
		t.Fatal(err)
	}
	if b, err = st.CreateProject(store.Project{TeamID: team, Name: "beta", RepoURL: "https://example.com/x.git"}); err != nil {
		t.Fatal(err)
	}
	r, txt = proxy.NewRouter(), map[string][]string{}
	r.Set("alpha.ex.com", "127.0.0.1:1")
	r.Set("beta.ex.com", "127.0.0.1:2")
	m = &Manager{Store: st, Router: r, BaseDomain: "ex.com", PreviewDomain: "prev.net", LookupTXT: func(_ context.Context, name string) ([]string, error) {
		if v, ok := txt[name]; ok {
			return v, nil
		}
		return nil, errors.New("no such host")
	}}
	return m, r, txt, a, b
}

func prove(txt map[string][]string, d store.Domain) {
	name, value := Record(d)
	txt[name+"."] = append(txt[name+"."], value)
}

// A host is routed only once the TXT record holds this project's own value.
func TestVerifyBeforeRouting(t *testing.T) {
	m, r, txt, a, b := fixture(t)
	ctx := context.Background()
	const host = "www.shop.org"
	da, err := m.Add(a, host, store.ChallengeHTTP)
	if err != nil {
		t.Fatal(err)
	}
	db, err := m.Add(b, host, store.ChallengeHTTP)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Verify(ctx, a, host, allowed); !errors.Is(err, ErrNotProven) || r.Has(host) {
		t.Fatalf("no record: %v, routed %v", err, r.Has(host))
	}
	prove(txt, db)
	if _, err := m.Verify(ctx, a, host, allowed); !errors.Is(err, ErrNotProven) || r.Has(host) {
		t.Fatalf("another project's record: %v, routed %v", err, r.Has(host))
	}
	prove(txt, da) // next to b's record: both control the zone, first wins
	if d, err := m.Verify(ctx, a, host, allowed); err != nil || d.VerifiedAt.IsZero() || !r.Has(host) {
		t.Fatalf("proven: %+v %v", d, err)
	}
	if _, err := m.Verify(ctx, b, host, allowed); !errors.Is(err, store.ErrHostTaken) {
		t.Fatalf("takeover = %v", err)
	}
	// b dropping its worthless claim must not cut a's route.
	if err := m.Remove(b, host); err != nil || !r.Has(host) {
		t.Fatalf("remove of a pending claim: %v, routed %v", err, r.Has(host))
	}
	if err := m.Remove(a, host); err != nil || r.Has(host) {
		t.Fatalf("remove: %v, routed %v", err, r.Has(host))
	}
}

func TestReservedAndChallenge(t *testing.T) {
	m, _, _, a, _ := fixture(t)
	for _, h := range []string{"ex.com", "beta.ex.com", "api.ex.com", "a.b.ex.com", "x.prev.net", "prev.net", "localhost", "10.0.0.1", "*.shop.org"} {
		if _, err := m.Add(a, h, store.ChallengeHTTP); !errors.Is(err, validate.ErrInvalid) {
			t.Errorf("%s: %v", h, err)
		}
	}
	for _, c := range []string{"tls-alpn-01", store.ChallengeDNS} { // dns-01: no provider here
		if _, err := m.Add(a, "www.shop.org", c); !errors.Is(err, validate.ErrInvalid) {
			t.Errorf("challenge %q: %v", c, err)
		}
	}
}

// DNS-01 issuance starts at verification, never before, and Load brings
// routes and certificates back, except for names now inside hanrel's own
// domains.
func TestDNSChallengeAndLoad(t *testing.T) {
	m, _, txt, a, _ := fixture(t)
	certs := &fakeCerts{}
	m.Certs, m.DNS = certs, true
	for _, h := range []string{"www.shop.org", "app.later.io"} {
		d, err := m.Add(a, h, store.ChallengeDNS)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(certs.managed, h) {
			t.Fatalf("%s: certificate requested before verification", h)
		}
		prove(txt, d)
		if _, err := m.Verify(context.Background(), a, h, allowed); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Add(a, "pending.org", store.ChallengeDNS); err != nil {
		t.Fatal(err)
	}
	r2, c2 := proxy.NewRouter(), &fakeCerts{}
	r2.Set("alpha.later.io", "127.0.0.1:1")
	m2 := &Manager{Store: m.Store, Router: r2, Certs: c2, DNS: true, BaseDomain: "later.io"}
	if err := m2.Load(); err != nil {
		t.Fatal(err)
	}
	if !r2.Has("www.shop.org") || r2.Has("app.later.io") || r2.Has("pending.org") || !slices.Equal(c2.managed, []string{"www.shop.org"}) {
		t.Fatalf("after load: managed %v", c2.managed)
	}
	if err := m2.Remove(a, "www.shop.org"); err != nil || len(c2.managed) != 0 {
		t.Fatalf("remove: %v, managed %v", err, c2.managed)
	}
}

// A lookup that breaks says so without naming the box's resolver.
func TestVerifyHidesResolver(t *testing.T) {
	m, _, _, a, _ := fixture(t)
	if _, err := m.Add(a, "www.shop.org", store.ChallengeHTTP); err != nil {
		t.Fatal(err)
	}
	m.LookupTXT = func(context.Context, string) ([]string, error) {
		return nil, &net.DNSError{Err: "server misbehaving", Name: "_hanrel.www.shop.org", Server: "10.1.2.3:53"}
	}
	if _, err := m.Verify(context.Background(), a, "www.shop.org", allowed); !errors.Is(err, ErrNotProven) || strings.Contains(err.Error(), "10.1.2.3") {
		t.Fatalf("err = %v", err)
	}
}

// allowed is a caller who may still verify when the lookup is done.
func allowed() error { return nil }

// Internal mode uses DNS-01 for everything, domains added before the switch
// included.
func TestInternalMode(t *testing.T) {
	m, _, txt, a, _ := fixture(t)
	certs := &fakeCerts{}
	m.Certs, m.DNS = certs, true
	d, err := m.Add(a, "old.shop.org", "")
	if err != nil || d.Challenge != store.ChallengeHTTP {
		t.Fatalf("public default = %+v, %v", d, err)
	}
	prove(txt, d)
	if _, err := m.Verify(context.Background(), a, d.Host, allowed); err != nil || len(certs.managed) != 0 {
		t.Fatalf("public: %v, managed %v", err, certs.managed)
	}
	m.Internal = true
	if err := m.Load(); err != nil || !slices.Equal(certs.managed, []string{"old.shop.org"}) {
		t.Fatalf("load: %v, managed %v", err, certs.managed)
	}
	if _, err := m.Add(a, "new.shop.org", store.ChallengeHTTP); !errors.Is(err, validate.ErrInvalid) {
		t.Fatalf("http-01 in internal mode = %v", err)
	}
	if d, err := m.Add(a, "new.shop.org", ""); err != nil || d.Challenge != store.ChallengeDNS {
		t.Fatalf("internal default = %+v, %v", d, err)
	}
}

// DNS is asked once about all domains, side by side; only definite answers are
// told, and a hang ends with the caller's context or after lookupWait.
func TestPointHere(t *testing.T) {
	m, _, txt, a, _ := fixture(t)
	ctx := context.Background()
	if got, err := m.PointHere(ctx, a); err != nil || len(got) != 0 {
		t.Fatalf("without domains: %v %v", got, err)
	}
	hosts := []string{"gone.org", "here.org", "old.org", "pending.org", "slow.org"}
	for _, h := range hosts {
		d, err := m.Add(a, h, store.ChallengeHTTP)
		if err != nil {
			t.Fatal(err)
		}
		if h == "pending.org" {
			continue
		}
		prove(txt, d)
		if _, err := m.Verify(ctx, a, h, allowed); err != nil {
			t.Fatal(err)
		}
	}
	var asked atomic.Int32
	hang, broken := false, false
	m.LookupHost = func(ctx context.Context, h string) ([]string, error) {
		asked.Add(1)
		if hang {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		switch h {
		case "alpha.ex.com.":
			if broken {
				return nil, errors.New("timeout")
			}
			return []string{"203.0.113.7"}, nil
		case "here.org.":
			return []string{"203.0.113.7"}, nil
		case "old.org.":
			return []string{"198.51.100.1"}, nil
		case "gone.org.":
			return nil, &net.DNSError{IsNotFound: true}
		}
		return nil, errors.New("timeout")
	}
	got, err := m.PointHere(ctx, a)
	if want := map[string]bool{"here.org": true, "old.org": false, "gone.org": false}; err != nil || !maps.Equal(got, want) || asked.Load() != 5 {
		t.Fatalf("%v %v after %d lookups, want %v", got, err, asked.Load(), want)
	}
	broken = true // where this box is cannot be told
	if got, err := m.PointHere(ctx, a); err != nil || len(got) != 0 {
		t.Fatalf("without the box's own address: %v %v", got, err)
	}
	hang = true
	start := time.Now()
	if got, err := m.PointHere(ctx, a); err != nil || len(got) != 0 || time.Since(start) > lookupWait+2*time.Second {
		t.Fatalf("hanging: %v %v after %s", got, err, time.Since(start))
	}
	cctx, cancel := context.WithCancel(ctx)
	time.AfterFunc(50*time.Millisecond, cancel)
	start = time.Now()
	if got, _ := m.PointHere(cctx, a); len(got) != 0 || time.Since(start) > lookupWait/2 {
		t.Fatalf("cancelled: %v after %s", got, time.Since(start))
	}
}

func TestCheck(t *testing.T) {
	m, _, txt, a, b := fixture(t)
	ctx, missing := context.Background(), &net.DNSError{IsNotFound: true}
	hosts, looked := map[string][]string{"alpha.ex.com.": {"203.0.113.7", "2001:db8::7"}}, []string{}
	m.LookupHost = func(_ context.Context, h string) ([]string, error) {
		looked = append(looked, h)
		if v := hosts[h]; v != nil {
			return v, nil
		}
		return nil, missing
	}
	fails := m.LookupTXT // any other error than "not found"
	m.LookupTXT = func(ctx context.Context, n string) ([]string, error) {
		if v := txt[n]; v != nil {
			return v, nil
		}
		return nil, missing
	}
	d, err := m.Add(a, "www.shop.org", store.ChallengeHTTP)
	if err != nil {
		t.Fatal(err)
	}
	check := func() Status {
		t.Helper()
		s, err := m.Check(ctx, a, d.Host)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	name, _ := Record(d)
	if s := check(); s.Record != "missing" || s.Address != "" || s.Certificate != "" {
		t.Fatalf("pending: %+v", s)
	}
	txt[name+"."] = []string{"hanrel-verify=other"}
	if s := check(); s.Record != "different" {
		t.Fatalf("another value: %+v", s)
	}
	prove(txt, d)
	if s := check(); s.Record != "found" {
		t.Fatalf("proven: %+v", s)
	}
	if now, _ := m.Store.GetDomain(a.ID, d.Host); !now.VerifiedAt.IsZero() {
		t.Fatal("a check verified the domain")
	}
	if len(looked) != 0 {
		t.Fatal("looked up where a host points before its owner was proven")
	}
	ok := m.LookupTXT
	delete(txt, name+".")
	m.LookupTXT = fails
	if s := check(); s.Record != "unknown" {
		t.Fatalf("failed lookup: %+v", s)
	}
	m.LookupTXT = ok
	prove(txt, d)
	if _, err := m.Check(ctx, b, d.Host); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("another project: %v", err)
	}
	if _, err := m.Verify(ctx, a, d.Host, allowed); err != nil {
		t.Fatal(err)
	}

	for want, at := range map[string][]string{"missing": nil, "elsewhere": {"198.51.100.1"}, "here": {"198.51.100.1", "2001:db8::7"}} {
		hosts["www.shop.org."] = at
		if s := check(); s.Address != want || s.Record != "" || s.Certificate != "off" || !slices.Equal(s.Addresses, hosts["alpha.ex.com."]) {
			t.Errorf("points to %v: %+v", at, s)
		}
	}
	certs, later := &fakeCerts{}, time.Now().Add(time.Hour)
	m.Certs = certs
	for _, c := range []struct {
		expires      time.Time
		failed, want string
	}{{time.Time{}, "", "waiting"}, {time.Time{}, "dns", "failed"}, {later, "", "active"}, {later, "caa", "active"}} {
		certs.expires, certs.failed = c.expires, c.failed
		if s := check(); s.Certificate != c.want || s.Failure != c.failed || (s.ExpiresAt != nil) != !c.expires.IsZero() {
			t.Errorf("%+v: %+v", c, s)
		}
	}
}
