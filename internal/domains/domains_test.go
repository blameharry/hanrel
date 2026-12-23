package domains

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

type fakeCerts struct{ managed []string }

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
