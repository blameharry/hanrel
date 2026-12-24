// Package domains owns custom domains: who may claim a host, the DNS proof
// that the claimant controls it, and the route and certificate it gets once
// proven. Nothing is routed and no certificate is requested before that.
package domains

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// ErrNotProven means the TXT record is missing or has another value.
var ErrNotProven = errors.New("ownership not proven")

// Router is satisfied by *proxy.Router.
type Router interface {
	SetAlias(host, target string)
	DeleteAlias(host string)
}

// Certs is satisfied by *proxy.Certs.
type Certs interface {
	ManageDNS(ctx context.Context, host string) error
	Forget(host string)
	Certificate(ctx context.Context, host string) (expires time.Time, failed string)
}

// Manager serializes changes, so the store, the router and the certificates
// never disagree about a host.
type Manager struct {
	Store                     *store.Store
	Router                    Router
	BaseDomain, PreviewDomain string
	Certs                     Certs // nil without TLS
	DNS                       bool  // there is a DNS provider: DNS-01 works
	Internal                  bool  // HTTP-01 cannot work: every domain uses DNS-01
	// LookupTXT is net.DefaultResolver.LookupTXT outside tests.
	LookupTXT func(ctx context.Context, name string) ([]string, error)
	// LookupHost is net.DefaultResolver.LookupHost outside tests.
	LookupHost func(ctx context.Context, host string) ([]string, error)

	mu sync.Mutex
}

// Record is the TXT record that proves control of a domain.
func Record(d store.Domain) (name, value string) {
	return "_hanrel." + d.Host, "hanrel-verify=" + d.Token
}

// allowed refuses names inside hanrel's own namespace: there a custom
// domain could shadow another project's host, a preview or the API.
// ponytail: this includes the bare base domain, which no project can serve.
func (m *Manager) allowed(host string) error {
	if err := validate.Domain(host); err != nil {
		return err
	}
	for _, d := range []string{m.BaseDomain, m.PreviewDomain} {
		if d != "" && validate.Under(host, d) {
			return fmt.Errorf("%w: domain: names at or under %s are served by hanrel itself", validate.ErrInvalid, d)
		}
	}
	return nil
}

// Add claims host for p, pending until Verify. challenge "" picks the
// mode's default.
func (m *Manager) Add(p store.Project, host, challenge string) (store.Domain, error) {
	if err := m.allowed(host); err != nil {
		return store.Domain{}, err
	}
	if challenge == "" {
		challenge = store.ChallengeHTTP
		if m.Internal {
			challenge = store.ChallengeDNS
		}
	}
	switch {
	case challenge == store.ChallengeHTTP && m.Internal:
		return store.Domain{}, fmt.Errorf("%w: challenge: this server runs in internal mode, where only %s works", validate.ErrInvalid, store.ChallengeDNS)
	case challenge != store.ChallengeHTTP && challenge != store.ChallengeDNS:
		return store.Domain{}, fmt.Errorf("%w: challenge: must be %s or %s", validate.ErrInvalid, store.ChallengeHTTP, store.ChallengeDNS)
	case challenge == store.ChallengeDNS && (m.Certs == nil || !m.DNS):
		return store.Domain{}, fmt.Errorf("%w: challenge: %s needs TLS and a DNS provider (hanrel dns set), and that provider's token must cover the domain's zone", validate.ErrInvalid, store.ChallengeDNS)
	}
	return m.Store.AddDomain(p.ID, host, challenge)
}

// Verify looks for the claim's TXT record and, when it is there, routes the
// host to p. Verifying a verified domain does nothing. The lookup can take
// seconds, so still, which says whether the caller may do this, is asked
// after it; its error ends the call with nothing changed.
func (m *Manager) Verify(ctx context.Context, p store.Project, host string, still func() error) (store.Domain, error) {
	d, err := m.Store.GetDomain(p.ID, host)
	if err != nil || !d.VerifiedAt.IsZero() {
		return d, err
	}
	name, want := Record(d)
	lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// The trailing dot keeps the resolver's search domains out: a match in
	// the box's own search domain would prove nothing about host.
	got, err := m.LookupTXT(lctx, name+".")
	if err != nil && !notFound(err) {
		// The error names the box's resolver: for the log, not the caller.
		slog.Warn("custom domain lookup", "name", name, "err", err)
		return d, fmt.Errorf("%w: looking up TXT %s failed; try again later", ErrNotProven, name)
	}
	if !slices.Contains(got, want) {
		return d, fmt.Errorf("%w: TXT %s does not have the value %s", ErrNotProven, name, want)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Removed and added again during the lookup: the proof was for a token
	// that is gone.
	if now, err := m.Store.GetDomain(p.ID, host); err != nil || now.Token != d.Token {
		return d, errors.Join(ErrNotProven, err)
	}
	if err := still(); err != nil {
		return d, err
	}
	if err := m.Store.VerifyDomain(p.ID, host); err != nil {
		return d, err
	}
	if d, err = m.Store.GetDomain(p.ID, host); err != nil {
		return d, err
	}
	m.up(p, d)
	return d, nil
}

// Status is what Check found out about a domain.
type Status struct {
	// Record is the TXT record of a pending domain: "found", "missing",
	// "different" (there is one with another value) or "unknown" (the lookup
	// failed). "" once verified: it is not looked at again.
	Record string `json:"record,omitempty"`
	// Address is where a verified domain points: "here", "elsewhere" (which
	// can be a proxy in front of this box), "missing" or "unknown".
	Address string `json:"address,omitempty"`
	// Addresses are this box's own, for the A and AAAA records of a
	// verified domain.
	Addresses []string `json:"addresses"`
	// Certificate is of a verified domain: "active", "waiting", "failed" or
	// "off" (serve runs without TLS). Failure says why the newest attempt
	// failed, also while an older certificate is still active.
	Certificate string     `json:"certificate,omitempty"`
	Failure     string     `json:"failure,omitempty"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
}

// Check looks at a domain's DNS records and certificate and changes nothing.
// Where a host points is looked up, and told, only once its owner is proven:
// the box's resolver may know names that others must not learn about.
func (m *Manager) Check(ctx context.Context, p store.Project, host string) (Status, error) {
	d, err := m.Store.GetDomain(p.ID, host)
	if err != nil {
		return Status{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	s := Status{Addresses: []string{}}
	if d.VerifiedAt.IsZero() {
		name, want := Record(d)
		got, err := m.LookupTXT(ctx, name+".")
		switch {
		case slices.Contains(got, want):
			s.Record = "found"
		case err != nil && !notFound(err):
			s.Record = "unknown"
		case len(got) > 0:
			s.Record = "different"
		default:
			s.Record = "missing"
		}
		return s, nil
	}
	own, err := m.LookupHost(ctx, deploy.Host(p, m.BaseDomain)+".")
	if err == nil {
		s.Addresses = own
	}
	got, err := m.LookupHost(ctx, d.Host+".")
	s.Address = address(own, got, err)
	if m.Certs == nil {
		s.Certificate = "off"
		return s, nil
	}
	expires, failed := m.Certs.Certificate(ctx, d.Host)
	s.Failure = failed
	switch {
	case !expires.IsZero():
		s.Certificate, s.ExpiresAt = "active", &expires
	case failed != "":
		s.Certificate = "failed"
	default:
		s.Certificate = "waiting"
	}
	return s, nil
}

// lookupWait bounds asking DNS about all domains of a project together.
const lookupWait = 3 * time.Second

// PointHere asks DNS, once and side by side, which of p's verified domains point
// at this box. A host it got no definite answer for is not in the result. A
// domain behind a proxy counts as elsewhere: nothing tells the two apart.
func (m *Manager) PointHere(ctx context.Context, p store.Project) (map[string]bool, error) {
	ds, err := m.Store.ListDomains(p.ID)
	ds = slices.DeleteFunc(ds, func(d store.Domain) bool { return d.VerifiedAt.IsZero() })
	if err != nil || len(ds) == 0 {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, lookupWait)
	defer cancel()
	var wg sync.WaitGroup
	var own []string
	wg.Go(func() { own, _ = m.LookupHost(ctx, deploy.Host(p, m.BaseDomain)+".") }) // without an answer every address is unknown
	at := make([]func() string, len(ds))
	for i, d := range ds {
		wg.Go(func() {
			got, err := m.LookupHost(ctx, d.Host+".")
			at[i] = func() string { return address(own, got, err) }
		})
	}
	wg.Wait()
	out := map[string]bool{}
	for i, d := range ds {
		if a := at[i](); a != "unknown" {
			out[d.Host] = a == "here"
		}
	}
	return out, nil
}

// address is Status.Address of a host that resolves to got, or fails with err,
// on a box at own.
func address(own, got []string, err error) string {
	switch {
	case err != nil && !notFound(err), len(own) == 0:
		return "unknown"
	case len(got) == 0:
		return "missing"
	case slices.ContainsFunc(got, func(a string) bool { return slices.Contains(own, a) }):
		return "here"
	}
	return "elsewhere"
}

func notFound(err error) bool {
	de, ok := errors.AsType[*net.DNSError](err)
	return ok && de.IsNotFound
}

// Remove drops p's claim and stops serving the host.
func (m *Manager) Remove(p store.Project, host string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, err := m.Store.GetDomain(p.ID, host)
	if err != nil {
		return err
	}
	if err := m.Store.DeleteDomain(p.ID, host); err != nil {
		return err
	}
	if !d.VerifiedAt.IsZero() { // otherwise the host may be another project's by now
		m.down(host)
	}
	return nil
}

// Release removes the verified claim on host, whichever project holds it, so
// that its current owner can verify it. For the box owner: a domain can
// change hands while its old project keeps the claim. audit runs once the
// holder is known and before anything changes; its error stops the release.
func (m *Manager) Release(host string, audit func(holder store.Project) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, err := m.Store.VerifiedDomain(host)
	if err != nil {
		return err
	}
	p, err := m.Store.ProjectByID(d.ProjectID)
	if err != nil {
		return err
	}
	if err := audit(p); err != nil {
		return err
	}
	if err := m.Store.DeleteDomain(p.ID, host); err != nil {
		return err
	}
	m.down(host)
	return nil
}

// down stops routing host and drops its certificate.
func (m *Manager) down(host string) {
	m.Router.DeleteAlias(host)
	if m.Certs != nil {
		m.Certs.Forget(host)
	}
}

// Load routes every verified domain, at startup.
func (m *Manager) Load() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ds, err := m.Store.VerifiedDomains()
	if err != nil {
		return err
	}
	for _, d := range ds {
		// The base or preview domain may have changed since it was added.
		if err := m.allowed(d.Host); err != nil {
			slog.Warn("custom domain not served", "host", d.Host, "err", err)
			continue
		}
		p, err := m.Store.ProjectByID(d.ProjectID)
		if err != nil {
			return err
		}
		m.up(p, d)
	}
	return nil
}

// up routes d to p's production host, whatever deploy that serves.
func (m *Manager) up(p store.Project, d store.Domain) {
	m.Router.SetAlias(d.Host, deploy.Host(p, m.BaseDomain))
	if d.Challenge != store.ChallengeDNS && !m.Internal {
		return // HTTP-01: issued on the first request
	}
	if m.Certs == nil {
		return // no TLS
	}
	// Issuance outlives the request that verified the domain.
	if err := m.Certs.ManageDNS(context.Background(), d.Host); err != nil {
		slog.Warn("no certificate for custom domain", "host", d.Host, "err", err)
	}
}
