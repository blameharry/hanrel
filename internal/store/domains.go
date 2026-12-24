package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/validate"
)

// The ACME challenges a custom domain's certificate can use.
const (
	ChallengeHTTP = "http-01"
	ChallengeDNS  = "dns-01"
)

// Domain is a project's claim on a host. It routes nothing and gets no
// certificate until it is verified.
type Domain struct {
	ProjectID string
	Host      string
	Challenge string
	// Token is what the owner publishes to prove control of Host.
	Token      string
	VerifiedAt time.Time // zero: pending
	// Reaches is whether Host points at this box, as DNS last said: a domain is
	// verified before it moves here.
	Reaches   bool
	CreatedAt time.Time
}

const domainCols = `project_id, host, challenge, token, verified_at, created_at, reaches`

func scanDomain(row interface{ Scan(...any) error }) (Domain, error) {
	var d Domain
	var verified, created int64
	if err := row.Scan(&d.ProjectID, &d.Host, &d.Challenge, &d.Token, &verified, &created, &d.Reaches); err != nil {
		return d, err
	}
	if verified != 0 {
		d.VerifiedAt = time.Unix(0, verified)
	}
	d.CreatedAt = time.Unix(0, created)
	return d, nil
}

// maxDomains caps a project's domains. Every name costs an order at the
// box's one ACME account, whose limits all teams share.
const maxDomains = 50

// ErrTooMany means the project is at maxDomains.
var ErrTooMany = fmt.Errorf("a project can have at most %d domains", maxDomains)

// AddDomain records a pending claim with a fresh token. ErrExists: the
// project already has this host. ErrHostTaken: another project holds it
// verified. A pending claim elsewhere is no obstacle, so nobody can squat a
// host they do not control.
func (s *Store) AddDomain(projectID, host, challenge string) (Domain, error) {
	if err := validate.Domain(host); err != nil {
		return Domain{}, err
	}
	b := make([]byte, 16)
	rand.Read(b)
	d := Domain{ProjectID: projectID, Host: host, Challenge: challenge, Token: hex.EncodeToString(b), CreatedAt: time.Now()}
	tx, err := s.db.Begin()
	if err != nil {
		return Domain{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	var mine, held int
	if err := tx.QueryRow(`SELECT COUNT(*) FILTER (WHERE project_id = ?), COUNT(*) FILTER (WHERE verified_at != 0) FROM domains WHERE host = ?`, projectID, host).Scan(&mine, &held); err != nil {
		return Domain{}, err
	}
	switch {
	case mine > 0:
		return Domain{}, ErrExists
	case held > 0:
		return Domain{}, ErrHostTaken
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM domains WHERE project_id = ?`, projectID).Scan(&n); err != nil {
		return Domain{}, err
	}
	if n >= maxDomains {
		return Domain{}, ErrTooMany
	}
	if _, err := tx.Exec(`INSERT INTO domains (`+domainCols+`) VALUES (?, ?, ?, ?, 0, ?, 0)`, d.ProjectID, d.Host, d.Challenge, d.Token, d.CreatedAt.UnixNano()); err != nil {
		return Domain{}, fmt.Errorf("add domain: %w", err)
	}
	return d, tx.Commit()
}

// GetDomain finds host among projectID's domains only.
func (s *Store) GetDomain(projectID, host string) (Domain, error) {
	d, err := scanDomain(s.db.QueryRow(`SELECT `+domainCols+` FROM domains WHERE project_id = ? AND host = ?`, projectID, host))
	return d, notFound(err)
}

// VerifiedDomain finds the one verified claim on host, in any project. It is
// not team scoped: only the box owner's release uses it.
func (s *Store) VerifiedDomain(host string) (Domain, error) {
	d, err := scanDomain(s.db.QueryRow(`SELECT `+domainCols+` FROM domains WHERE host = ? AND verified_at != 0`, host))
	return d, notFound(err)
}

// VerifyDomain marks projectID's claim on host verified. The unique index
// makes this the one place a host is won: ErrHostTaken if another project
// holds it.
func (s *Store) VerifyDomain(projectID, host string) error {
	err := mustAffect(s.db.Exec(`UPDATE domains SET verified_at = ? WHERE project_id = ? AND host = ?`, now(), projectID, host))
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return ErrHostTaken
	}
	return err
}

// SetDomainsReach records for each host of projectID in here whether it points
// at this box. Hosts that are not in it keep what they have.
func (s *Store) SetDomainsReach(projectID string, here map[string]bool) error {
	return s.tx(func(tx *sql.Tx) error {
		for host, reaches := range here {
			if _, err := tx.Exec(`UPDATE domains SET reaches = ? WHERE project_id = ? AND host = ? AND verified_at != 0`, reaches, projectID, host); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteDomain removes projectID's claim on host, verified or not.
func (s *Store) DeleteDomain(projectID, host string) error {
	return mustAffect(s.db.Exec(`DELETE FROM domains WHERE project_id = ? AND host = ?`, projectID, host))
}

// ListDomains returns a project's domains by host.
func (s *Store) ListDomains(projectID string) ([]Domain, error) {
	return s.domains(`WHERE project_id = ? ORDER BY host`, projectID)
}

// VerifiedDomains returns the verified domains of every team, for routing.
func (s *Store) VerifiedDomains() ([]Domain, error) {
	return s.domains(`WHERE verified_at != 0 ORDER BY host`)
}

func (s *Store) domains(query string, args ...any) ([]Domain, error) {
	rows, err := s.db.Query(`SELECT `+domainCols+` FROM domains `+query, args...) //nolint:gosec // domainCols and every query passed here are constants; values are bound as args
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []Domain
	for rows.Next() {
		d, err := scanDomain(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
