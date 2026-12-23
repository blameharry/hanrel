package store

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/blameharry/hanrel/internal/validate"
)

// Service.ManagedBy values. A blueprint service is declared in the
// production branch's hanrel.yaml. A preview one is declared only by some
// other branch's: it has no production host and never runs in production.
const (
	ManagedBlueprint = "blueprint"
	ManagedPreview   = "preview"
)

// Declared is one service of a hanrel.yaml, checked by the blueprint package.
type Declared struct {
	Name, Type string
	Config     ServiceConfig
	// Values are the sealed values the file sets, by environment and key.
	Values map[string]map[string][]byte
	// Defaults are sealed values stored only where the key has none, by
	// environment and key.
	Defaults map[string]map[string][]byte
}

// match finds the row of each declared service in rows, nil for a new one: by
// name, except that the project's primary service, when no declared one has
// its name, is the first declared public service that has no row. So a
// file's main site takes over the project's own host whatever it is called.
func match(rows []Service, decl []Declared) ([]*Service, error) {
	out := make([]*Service, len(decl))
	var primary *Service
	for i := range rows {
		if rows[i].Primary {
			primary = &rows[i]
		}
	}
	for i, d := range decl {
		for j := range rows {
			if rows[j].Name == d.Name {
				out[i] = &rows[j]
			}
		}
	}
	if primary != nil && !slices.ContainsFunc(decl, func(d Declared) bool { return d.Name == primary.Name }) {
		if i := slices.IndexFunc(decl, func(d Declared) bool { return Public(d.Type) }); i >= 0 && out[i] == nil {
			out[i] = primary
		}
	}
	for i, d := range decl {
		if r := out[i]; r != nil && r.Type != d.Type && (!Public(r.Type) || !Public(d.Type)) {
			return nil, fmt.Errorf("%w: service %s: is a %s service; to make it %s, delete it first or use another name", validate.ErrInvalid, d.Name, r.Type, d.Type)
		}
	}
	return out, nil
}

// ApplyBlueprint makes projectID's services what decl declares, in one
// transaction, and returns the declared ones in order. Declared services
// become read only in the API, with exactly the env values the file sets on
// top of the ones set through the API; a key with both is refused, and the
// API's value is never touched. A service the file
// no longer declares keeps running and becomes editable again, without the
// file's values. entry, if not nil, is recorded in the same transaction.
func (s *Store) ApplyBlueprint(projectID string, decl []Declared, entry *AuditEntry) ([]Service, error) {
	p, err := s.ProjectByID(projectID)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	rows, err := queryServices(tx, whereProject, projectID)
	if err != nil {
		return nil, err
	}
	matched, err := match(rows, decl)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.ManagedBy != ManagedBlueprint || slices.ContainsFunc(matched, func(m *Service) bool { return m != nil && m.ID == r.ID }) {
			continue
		}
		if _, err := tx.Exec(`UPDATE services SET managed_by = '' WHERE id = ?`, r.ID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`DELETE FROM blueprint_env WHERE service_id = ?`, r.ID); err != nil {
			return nil, err
		}
	}
	out := make([]Service, len(decl))
	for i, d := range decl {
		host := p.Name
		if matched[i] == nil || !matched[i].Primary {
			if host, err = serviceHost(p.Name, d.Name, d.Type); err != nil {
				return nil, err
			}
		}
		if matched[i] == nil {
			if out[i], err = insertService(tx, Service{ProjectID: projectID, Name: d.Name, Type: d.Type, Host: host, ManagedBy: ManagedBlueprint, Config: d.Config}); err != nil {
				return nil, fmt.Errorf("service %s: %w", d.Name, err)
			}
		} else {
			svc := *matched[i]
			svc.Name, svc.Type, svc.Host, svc.ManagedBy, svc.Config = d.Name, d.Type, host, ManagedBlueprint, d.Config.withDefaults(d.Type)
			if err := svc.Config.Validate(svc.Type); err != nil {
				return nil, fmt.Errorf("service %s: %w", d.Name, err)
			}
			cfg, err := json.Marshal(svc.Config)
			if err != nil {
				return nil, err
			}
			if _, err := tx.Exec(`UPDATE services SET name = ?, type = ?, host = ?, managed_by = ?, config = ? WHERE id = ?`, svc.Name, svc.Type, svc.Host, svc.ManagedBy, string(cfg), svc.ID); err != nil {
				if strings.Contains(err.Error(), "services.host") {
					err = fmt.Errorf("%w: %s", ErrHostTaken, svc.Host)
				}
				return nil, fmt.Errorf("service %s: %w", d.Name, err)
			}
			out[i] = svc
		}
		if err := clash(tx, out[i].ID, d); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`DELETE FROM blueprint_env WHERE service_id = ?`, out[i].ID); err != nil {
			return nil, err
		}
		for environment, vals := range d.Values {
			for k, v := range vals {
				if _, err := tx.Exec(`INSERT INTO blueprint_env (service_id, environment, key, sealed) VALUES (?, ?, ?, ?)`, out[i].ID, environment, k, v); err != nil {
					return nil, err
				}
			}
		}
		if err := setDefaults(tx, out[i].ID, d.Defaults); err != nil {
			return nil, err
		}
	}
	if entry != nil {
		if err := audit(tx, *entry); err != nil {
			return nil, err
		}
	}
	return out, tx.Commit()
}

// clash refuses a file that sets a key someone also set through the API: which
// of the two is meant is for a person to say. The API's value stays as it is.
// A generated value nobody replaced gives way.
func clash(q querier, serviceID string, d Declared) error {
	in := map[string][]string{} // environments by key
	for _, environment := range []string{EnvProduction, EnvPreview} {
		for k := range d.Values[environment] {
			var set bool
			if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM env WHERE service_id = ? AND environment = ? AND key = ? AND generated = 0)`, serviceID, environment, k).Scan(&set); err != nil {
				return err
			}
			if set {
				in[k] = append(in[k], environment)
			}
		}
	}
	if len(in) == 0 {
		return nil
	}
	var keys []string
	for _, k := range slices.Sorted(maps.Keys(in)) {
		keys = append(keys, k+" ("+strings.Join(in[k], ", ")+")")
	}
	return fmt.Errorf("%w: service %s: the file sets a value for %s, which already has one set through the API; to keep that one, mark the key sync: false or take it out of the file", validate.ErrInvalid, d.Name, strings.Join(keys, ", "))
}

func setDefaults(q querier, serviceID string, defaults map[string]map[string][]byte) error {
	for environment, vals := range defaults {
		for k, v := range vals {
			if _, err := q.Exec(`INSERT INTO env (service_id, environment, key, sealed, generated) VALUES (?, ?, ?, ?, 1) ON CONFLICT (service_id, environment, key) DO NOTHING`, serviceID, environment, k, v); err != nil {
				return err
			}
		}
	}
	return nil
}

// PreviewServices returns the services decl, another branch's hanrel.yaml,
// declares, as they run in that branch's preview: the project's own services
// with decl's config, which is not stored. A service only the branch has is
// recorded as a preview one. Nothing production runs changes.
func (s *Store) PreviewServices(projectID string, decl []Declared) ([]Service, error) {
	p, err := s.ProjectByID(projectID)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	rows, err := queryServices(tx, whereProject, projectID)
	if err != nil {
		return nil, err
	}
	matched, err := match(rows, decl)
	if err != nil {
		return nil, err
	}
	out := make([]Service, len(decl))
	for i, d := range decl {
		if _, err := serviceHost(p.Name, d.Name, d.Type); err != nil && (matched[i] == nil || !matched[i].Primary) {
			return nil, err // its preview hosts derive from the same label
		}
		if matched[i] == nil {
			if out[i], err = insertService(tx, Service{ProjectID: projectID, Name: d.Name, Type: d.Type, ManagedBy: ManagedPreview, Config: d.Config}); err != nil {
				return nil, fmt.Errorf("service %s: %w", d.Name, err)
			}
		} else {
			out[i] = *matched[i]
			if out[i].Type != d.Type {
				return nil, fmt.Errorf("%w: service %s: changing it from %s to %s cannot be previewed; it applies once the production branch deploys", validate.ErrInvalid, d.Name, out[i].Type, d.Type)
			}
			if err := d.Config.Validate(d.Type); err != nil {
				return nil, fmt.Errorf("service %s: %w", d.Name, err)
			}
			out[i].Config = d.Config.withDefaults(d.Type)
		}
		if err := clash(tx, out[i].ID, Declared{Name: d.Name, Values: map[string]map[string][]byte{EnvPreview: d.Values[EnvPreview]}}); err != nil {
			return nil, err
		}
		if err := setDefaults(tx, out[i].ID, map[string]map[string][]byte{EnvPreview: d.Defaults[EnvPreview]}); err != nil {
			return nil, err
		}
	}
	return out, tx.Commit()
}

// DropPreviewServices deletes projectID's preview services that no open
// preview deployed and that hold no env anyone set (someone may have set a
// value ahead of the merge; a generated one does not count).
func (s *Store) DropPreviewServices(projectID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	const gone = `SELECT id FROM services WHERE project_id = ? AND managed_by = 'preview' AND deleting = 0
  AND NOT EXISTS (SELECT 1 FROM env WHERE service_id = services.id AND generated = 0)
  AND NOT EXISTS (SELECT 1 FROM deploys d JOIN previews v ON v.id = d.preview_id WHERE d.service_id = services.id AND v.state != 'closed')`
	for _, q := range []string{
		`DELETE FROM env WHERE generated = 1 AND service_id IN (` + gone + `)`,
		`DELETE FROM cron_runs WHERE service_id IN (` + gone + `)`,
		`DELETE FROM services WHERE id IN (` + gone + `)`,
	} {
		if _, err := tx.Exec(q, projectID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// EnvKeys returns the keys of every environment of projectID's services, by
// service ID. Never a value.
func (s *Store) EnvKeys(projectID string) (map[string][]string, error) {
	rows, err := s.db.Query(`SELECT e.service_id, e.key FROM (SELECT service_id, key FROM env UNION SELECT service_id, key FROM blueprint_env) e JOIN services s ON s.id = e.service_id WHERE s.project_id = ? ORDER BY e.key`, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := map[string][]string{}
	for rows.Next() {
		var id, k string
		if err := rows.Scan(&id, &k); err != nil {
			return nil, err
		}
		out[id] = append(out[id], k)
	}
	return out, rows.Err()
}
