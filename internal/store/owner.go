package store

import (
	"fmt"
	"regexp"
	"strings"
)

var idRe = regexp.MustCompile(`(?:^|[^a-z0-9])((d|r|s|pv|p|tm|db|pd|ps)_[0-9a-f]{24})(?:[^0-9a-f]|$)`)

// owners is where each kind of ID has its row.
var owners = map[string]string{
	"d":  `SELECT EXISTS (SELECT 1 FROM deploys WHERE id = ?)`,
	"r":  `SELECT EXISTS (SELECT 1 FROM cron_runs WHERE id = ?)`,
	"s":  `SELECT EXISTS (SELECT 1 FROM services WHERE id = ?1) OR EXISTS (SELECT 1 FROM preview_services WHERE id = ?1)`,
	"pv": `SELECT EXISTS (SELECT 1 FROM previews WHERE id = ?)`,
	"p":  `SELECT EXISTS (SELECT 1 FROM projects WHERE id = ?)`,
	"tm": `SELECT EXISTS (SELECT 1 FROM teams WHERE id = ?)`,
	"db": `SELECT EXISTS (SELECT 1 FROM databases WHERE id = ?)`,
	"pd": `SELECT EXISTS (SELECT 1 FROM preview_databases WHERE id = ?)`,
	"ps": `SELECT EXISTS (SELECT 1 FROM preview_servers WHERE id = ?)`,
}

// Owned reports whether this database has what a container or volume name says
// it belongs to: hanrel puts the random ID of the deploy, run, service,
// preview, database, project or team into every such name, and a project's own
// name can hold none ('_'). A name without an ID (the default team's builder)
// counts as owned: nothing says otherwise.
func (s *Store) Owned(name string) (bool, error) {
	for {
		m := idRe.FindStringSubmatchIndex(name)
		if m == nil {
			return true, nil
		}
		var ok bool
		if err := s.db.QueryRow(owners[name[m[4]:m[5]]], name[m[2]:m[3]]).Scan(&ok); err != nil {
			return false, fmt.Errorf("owner of %s: %w", name, err)
		}
		if !ok {
			return false, nil
		}
		name = name[m[3]:]
	}
}

// Interrupted is the error of a deploy a restart cut off.
const Interrupted = "interrupted by restart"

// Spent reports whether the scratch volumes of the container called name may go
// with it: its deploy or run is over, which nothing takes back. One a restart
// cut off is not sure to be: in a hanrel.db that was put back it can have gone
// live long ago.
func (s *Store) Spent(name string) (bool, error) {
	if ok, err := s.Owned(name); err != nil || !ok {
		return false, err
	}
	var open bool
	m := idRe.FindStringSubmatch(name)
	if m == nil || m[2] != "d" {
		return m != nil, nil
	}
	err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM deploys WHERE id = ? AND (status IN ('building', 'starting') OR error = ?))`, m[1], Interrupted).Scan(&open)
	return !open, err
}

// Closed reports whether a volume is of a preview that is closed, or of a preview
// server whose previews all are.
func (s *Store) Closed(volume string) (bool, error) {
	var ok bool
	for _, m := range idRe.FindAllStringSubmatch(strings.ReplaceAll(volume, "-", "--"), -1) {
		var err error
		switch m[2] {
		case "pv":
			err = s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM previews WHERE id = ? AND state = 'closed')`, m[1]).Scan(&ok)
		case "ps":
			err = s.db.QueryRow(`SELECT NOT EXISTS (SELECT 1 FROM preview_databases d JOIN previews v ON v.id = d.preview_id WHERE d.server_id = ? AND v.state != 'closed')`, m[1]).Scan(&ok)
		default:
			continue
		}
		return ok, err
	}
	return false, nil
}

// HadProjects reports whether a project was ever created here. The audit log is
// append only, so it still says so once all of them are deleted; one that is
// empty, or a copy from before the first, does not.
func (s *Store) HadProjects() (bool, error) {
	var ok bool
	err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM projects) OR EXISTS (SELECT 1 FROM audit WHERE action LIKE 'projects:%')`).Scan(&ok)
	return ok, err
}

// DeploysWithImage returns every deploy that records an image.
func (s *Store) DeploysWithImage() ([]Deploy, error) {
	return s.deploys(`WHERE image != '' ORDER BY created_at, rowid`)
}
