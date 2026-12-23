package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

func domainFixture(t *testing.T) (s *Store, a, b Project) {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	team, err := s.CreateTeam("b")
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		p    *Project
		team string
		name string
	}{{&a, DefaultTeam, "alpha"}, {&b, team, "beta"}} {
		if *x.p, err = s.CreateProject(Project{TeamID: x.team, Name: x.name, RepoURL: "https://example.com/x.git"}); err != nil {
			t.Fatal(err)
		}
	}
	return s, a, b
}

// Pending claims never block another project; the first to verify holds the
// host until it lets go.
func TestDomainOneVerifiedHolder(t *testing.T) {
	s, a, b := domainFixture(t)
	const host = "www.shop.org"
	da, err := s.AddDomain(a.ID, host, ChallengeHTTP)
	if err != nil {
		t.Fatal(err)
	}
	db, err := s.AddDomain(b.ID, host, ChallengeHTTP)
	if err != nil {
		t.Fatalf("a pending claim blocked another project: %v", err)
	}
	if da.Token == db.Token || len(da.Token) != 32 {
		t.Fatalf("tokens %q %q", da.Token, db.Token)
	}
	if _, err := s.AddDomain(a.ID, host, ChallengeHTTP); !errors.Is(err, ErrExists) {
		t.Fatalf("second add = %v", err)
	}
	if err := s.VerifyDomain(b.ID, host); err != nil {
		t.Fatal(err)
	}
	if err := s.VerifyDomain(a.ID, host); !errors.Is(err, ErrHostTaken) {
		t.Fatalf("takeover by verify = %v", err)
	}
	if err := s.DeleteDomain(a.ID, host); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDomain(a.ID, host, ChallengeHTTP); !errors.Is(err, ErrHostTaken) {
		t.Fatalf("add of a held host = %v", err)
	}
	vs, err := s.VerifiedDomains()
	if err != nil || len(vs) != 1 || vs[0].ProjectID != b.ID || vs[0].VerifiedAt.IsZero() {
		t.Fatalf("verified = %+v, %v", vs, err)
	}
	if err := s.DeleteDomain(b.ID, host); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDomain(a.ID, host, ChallengeDNS); err != nil {
		t.Fatalf("a released host stays blocked: %v", err)
	}
	if _, err := s.AddDomain(a.ID, "x.org", "tls-alpn-01"); err == nil {
		t.Fatal("unknown challenge stored")
	}
	if err := s.VerifyDomain(b.ID, host); !errors.Is(err, ErrNotFound) {
		t.Fatalf("verify of another project's claim = %v", err)
	}
}

func TestDomainLimit(t *testing.T) {
	s, a, b := domainFixture(t)
	for i := range maxDomains {
		if _, err := s.AddDomain(a.ID, fmt.Sprintf("h%d.shop.org", i), ChallengeHTTP); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AddDomain(a.ID, "more.shop.org", ChallengeHTTP); !errors.Is(err, ErrTooMany) {
		t.Fatalf("over the limit = %v", err)
	}
	if _, err := s.AddDomain(b.ID, "more.shop.org", ChallengeHTTP); err != nil {
		t.Fatalf("another project is limited too: %v", err)
	}
}

// A database from before custom domains gains the table on open and keeps
// its projects.
func TestDomainsMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hanrel.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.CreateProject(Project{TeamID: DefaultTeam, Name: "alpha", RepoURL: "https://example.com/x.git"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE domains`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.AddDomain(p.ID, "www.shop.org", ChallengeHTTP); err != nil {
		t.Fatalf("after migration: %v", err)
	}
	if err := s.VerifyDomain(p.ID, "www.shop.org"); err != nil {
		t.Fatal(err)
	}
}
