package store

import (
	"fmt"
	"regexp"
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

// DeploysWithImage returns every deploy that records an image.
func (s *Store) DeploysWithImage() ([]Deploy, error) {
	return s.deploys(`WHERE image != '' ORDER BY created_at, rowid`)
}
