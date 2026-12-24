package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/validate"
)

// Service.ManagedBy values. A blueprint service is declared in the
// production branch's hanrel.yaml. A preview one is declared only by another
// branch's, and exists only in that branch's preview.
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
	// Sync are the keys marked sync: false.
	Sync []string
	// Links are the env vars that come from a database, by key.
	Links map[string]DeclaredLink
	// ServiceLinks are those that come from a service of the file, by key.
	ServiceLinks map[string]DeclaredServiceLink
}

// match finds the service of rows, a project's own, that each declared one is,
// nil for a new one. It is the one of the same name. A file takes over the
// primary service under another name only if free (nobody used the primary
// yet, or a file already manages it), if it does not declare the primary's
// name, and if exactly one of its public services is new: a file never gets
// an app's host and secrets by the order of its lines.
func match(rows []Service, decl []Declared, free bool) []*Service {
	out := make([]*Service, len(decl))
	named := false
	var primary *Service
	for j := range rows {
		if rows[j].Primary {
			primary = &rows[j]
		}
		for i, d := range decl {
			if rows[j].Name == d.Name {
				out[i] = &rows[j]
				named = named || rows[j].Primary
			}
		}
	}
	if primary == nil || named || !free {
		return out
	}
	only := -1
	for i, d := range decl {
		if out[i] == nil && Public(d.Type) {
			if only >= 0 {
				return out
			}
			only = i
		}
	}
	if only >= 0 {
		out[only] = primary
	}
	return out
}

// primaryFree reports whether a file may take over the project's primary
// service: one a file manages already, or the placeholder a project starts
// with, never deployed and with no variable, disk or custom domain (which
// serves the primary service, verified or not yet) anyone set.
func primaryFree(q querier, rows []Service) (bool, error) {
	i := slices.IndexFunc(rows, func(r Service) bool { return r.Primary })
	if i < 0 {
		return false, nil
	}
	p := rows[i]
	if p.ManagedBy == ManagedBlueprint {
		return true, nil
	}
	if p.Config.DiskPath != "" {
		return false, nil
	}
	var used bool
	err := q.QueryRow(`SELECT `+everDeployed+` OR EXISTS (SELECT 1 FROM env WHERE service_id = ? AND generated = 0) OR EXISTS (SELECT 1 FROM domains WHERE project_id = ?)`, p.ID, p.ID, p.ProjectID).Scan(&used)
	return !used, err
}

// ApplyBlueprint makes projectID's services what decl, the production
// branch's hanrel.yaml at commit, declares, in one transaction. It returns
// the declared ones in order and the names of those the file stopped
// declaring. Declared services become read only in the API, with exactly the
// env values the file sets on top of the ones set through the API; a key with
// both is refused, and the API's value is never touched. A service the file no
// longer declares is not changed in how it runs: it becomes editable and keeps
// the file's last values as its own. Whatever the file cannot have is an error
// that changes nothing. The same goes for the databases dbs declares and the
// links to them: one that is new or changed is left in status creating for the
// caller to bring up, and none is ever deleted. entry, if not nil, is recorded in the same transaction.
func (s *Store) ApplyBlueprint(projectID, commit string, decl []Declared, entry *AuditEntry, dbs ...DeclaredDatabase) (svcs []Service, left []string, err error) {
	p, err := s.ProjectByID(projectID)
	if err != nil {
		return nil, nil, err
	}
	tx, err := s.db.Begin() // takes the write lock: see CreateServiceDeploy
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	rows, err := queryServices(tx, whereProject, projectID)
	if err != nil {
		return nil, nil, err
	}
	free, err := primaryFree(tx, rows)
	if err != nil {
		return nil, nil, err
	}
	matched := match(rows, decl, free)
	for i, d := range decl {
		if r := matched[i]; r != nil && r.Type != d.Type && (!r.Primary || !free || !Public(d.Type)) {
			return nil, nil, fmt.Errorf("%w: service %s: the project already has a %s service of that name, and the file declares it as %s; delete the service first, or use another name", validate.ErrInvalid, d.Name, r.Type, d.Type)
		}
	}
	for _, r := range rows {
		if r.ManagedBy != ManagedBlueprint || slices.ContainsFunc(matched, func(m *Service) bool { return m != nil && m.ID == r.ID }) {
			continue
		}
		if err := keepValues(tx, r.ID, true, nil); err != nil {
			return nil, nil, err
		}
		if _, err := tx.Exec(`UPDATE services SET managed_by = '', left_commit = ? WHERE id = ?`, commit, r.ID); err != nil {
			return nil, nil, err
		}
		for _, q := range []string{`UPDATE database_links SET managed = 0 WHERE service_id = ?`, `UPDATE service_links SET managed = 0 WHERE service_id = ?`} {
			if _, err := tx.Exec(q, r.ID); err != nil {
				return nil, nil, err
			}
		}
		left = append(left, r.Name)
	}
	svcs = make([]Service, len(decl))
	for i, d := range decl {
		host := p.Name
		if matched[i] == nil || !matched[i].Primary {
			if host, err = serviceHost(p.Name, d.Name, d.Type); err != nil {
				return nil, nil, err
			}
		}
		if matched[i] == nil {
			if svcs[i], err = insertService(tx, Service{ProjectID: projectID, Name: d.Name, Type: d.Type, Host: host, ManagedBy: ManagedBlueprint, Config: d.Config}); err != nil {
				return nil, nil, fmt.Errorf("service %s: %w", d.Name, err)
			}
		} else {
			svc := *matched[i]
			if svc.Name != d.Name { // the primary service takes the file's name for it
				if taken, err := nameTaken(tx, projectID, d.Name); err != nil {
					return nil, nil, err
				} else if taken {
					return nil, nil, fmt.Errorf("service %s: %w", d.Name, ErrExists)
				}
			}
			svc.Name, svc.Type, svc.Host, svc.ManagedBy, svc.LeftBlueprint, svc.Config = d.Name, d.Type, host, ManagedBlueprint, "", d.Config.withDefaults(d.Type)
			if err := svc.Config.Validate(svc.Type); err != nil {
				return nil, nil, fmt.Errorf("service %s: %w", d.Name, err)
			}
			cfg, err := json.Marshal(svc.Config)
			if err != nil {
				return nil, nil, err
			}
			if _, err := tx.Exec(`UPDATE services SET name = ?, type = ?, host = ?, managed_by = ?, left_commit = '', config = ? WHERE id = ?`, svc.Name, svc.Type, svc.Host, svc.ManagedBy, string(cfg), svc.ID); err != nil {
				if strings.Contains(err.Error(), "services.host") {
					err = fmt.Errorf("%w: %s", ErrHostTaken, svc.Host)
				}
				return nil, nil, fmt.Errorf("service %s: %w", d.Name, err)
			}
			svcs[i] = svc
		}
		if err := clash(tx, svcs[i].ID, d); err != nil {
			return nil, nil, err
		}
		if err := keepValues(tx, svcs[i].ID, false, d.Sync); err != nil {
			return nil, nil, err
		}
		for environment, vals := range d.Values {
			for k, v := range vals {
				if _, err := tx.Exec(`INSERT INTO blueprint_env (service_id, environment, key, sealed) VALUES (?, ?, ?, ?)`, svcs[i].ID, environment, k, v); err != nil {
					return nil, nil, err
				}
			}
		}
		for environment, vals := range d.Defaults {
			for k, v := range vals {
				if _, err := tx.Exec(`INSERT INTO env (service_id, environment, key, sealed, generated) VALUES (?, ?, ?, ?, 1) ON CONFLICT (service_id, environment, key) DO NOTHING`, svcs[i].ID, environment, k, v); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	// After the services: a name moving from one to the other is taken until
	// the file that moves it has renamed the service.
	ids, err := applyDatabases(tx, projectID, dbs)
	if err != nil {
		return nil, nil, err
	}
	targets := map[string]string{}
	for i, d := range decl {
		targets[d.Name] = svcs[i].ID
	}
	for i, d := range decl {
		if err := applyLinks(tx, svcs[i].ID, d, ids); err != nil {
			return nil, nil, fmt.Errorf("service %s: %w", d.Name, err)
		}
		if err := applyServiceLinks(tx, svcs[i].ID, d, targets); err != nil {
			return nil, nil, fmt.Errorf("service %s: %w", d.Name, err)
		}
	}
	if entry != nil {
		if err := audit(tx, *entry); err != nil {
			return nil, nil, err
		}
	}
	return svcs, left, tx.Commit()
}

// keepValues ends the file's hold on a service's values: all of them, or those
// of keys, become the service's own, and the others go. A key marked sync:
// false that had a value in the file before thereby keeps it, which is what
// an exported file does.
func keepValues(q querier, serviceID string, all bool, keys []string) error {
	const keep = `INSERT INTO env (service_id, environment, key, sealed) SELECT service_id, environment, key, sealed FROM blueprint_env WHERE service_id = ? AND (? OR key = ?)
  ON CONFLICT (service_id, environment, key) DO UPDATE SET sealed = excluded.sealed, generated = 0 WHERE generated = 1`
	if all {
		keys = []string{""}
	}
	for _, k := range keys {
		if _, err := q.Exec(keep, serviceID, all, k); err != nil {
			return err
		}
	}
	_, err := q.Exec(`DELETE FROM blueprint_env WHERE service_id = ?`, serviceID)
	return err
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

// PreviewServices returns the services decl, a branch's hanrel.yaml, declares,
// as they run in that branch's preview pv. A service that is one of the
// project's own, of the same type, runs under its ID with decl's config, which
// is not stored; every other is recorded for this preview alone. Nothing the
// project's own services are is written, and nothing about them refuses the
// file but a key that also has a preview value set through the API.
func (s *Store) PreviewServices(pv Preview, decl []Declared) ([]Service, error) {
	p, err := s.ProjectByID(pv.ProjectID)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	rows, err := queryServices(tx, whereProject, p.ID)
	if err != nil {
		return nil, err
	}
	free, err := primaryFree(tx, rows)
	if err != nil {
		return nil, err
	}
	matched := match(rows, decl, free)
	out := make([]Service, len(decl))
	for i, d := range decl {
		if err := d.Config.Validate(d.Type); err != nil {
			return nil, fmt.Errorf("service %s: %w", d.Name, err)
		}
		cfg := d.Config.withDefaults(d.Type)
		r := matched[i]
		if r != nil && r.Type == d.Type {
			out[i] = *r
			out[i].Config = cfg
			if err := clash(tx, r.ID, Declared{Name: d.Name, Values: map[string]map[string][]byte{EnvPreview: d.Values[EnvPreview]}}); err != nil {
				return nil, err
			}
			continue
		}
		primary := r != nil && r.Primary
		if !primary {
			// Its preview hosts derive from this label, which must not be
			// another project's: that one's previews would be refused.
			host, err := serviceHost(p.Name, d.Name, d.Type)
			if err != nil {
				return nil, err
			}
			var taken bool
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM services WHERE host = ? AND host != '' AND project_id != ?)`, host, p.ID).Scan(&taken); err != nil {
				return nil, err
			}
			if taken {
				return nil, fmt.Errorf("service %s: %w: %s", d.Name, ErrHostTaken, host)
			}
		}
		if _, err := tx.Exec(`INSERT INTO preview_services (id, project_id, preview_id, name, type, is_primary, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)
  ON CONFLICT (preview_id, name) DO UPDATE SET type = excluded.type, is_primary = excluded.is_primary`, newID("s_"), p.ID, pv.ID, d.Name, d.Type, primary, now()); err != nil {
			return nil, err
		}
		if out[i], err = scanPreviewService(tx.QueryRow(`SELECT `+previewServiceCols+` FROM preview_services WHERE preview_id = ? AND name = ?`, pv.ID, d.Name)); err != nil {
			return nil, err
		}
		out[i].Config = cfg
	}
	return out, tx.Commit()
}

const previewServiceCols = `id, project_id, name, type, is_primary, created_at`

// scanPreviewService leaves Host and Config empty: neither exists outside a
// deploy.
func scanPreviewService(row interface{ Scan(...any) error }) (Service, error) {
	s := Service{ManagedBy: ManagedPreview}
	var at int64
	err := row.Scan(&s.ID, &s.ProjectID, &s.Name, &s.Type, &s.Primary, &at)
	s.CreatedAt, s.Config = time.Unix(0, at), s.Config.normalize()
	return s, notFound(err)
}

// DeployService returns the service a deploy is of: one of the project's own,
// or for a preview's deploy one only that preview has.
func (s *Store) DeployService(d Deploy) (Service, error) {
	svc, err := s.GetService(d.ProjectID, d.ServiceID)
	if d.PreviewID == "" || !errors.Is(err, ErrNotFound) {
		return svc, err
	}
	return scanPreviewService(s.db.QueryRow(`SELECT `+previewServiceCols+` FROM preview_services WHERE id = ? AND preview_id = ? AND project_id = ?`, d.ServiceID, d.PreviewID, d.ProjectID))
}

// servicesAnywhere selects the IDs of the services of project ?1 with the ID or
// name ?2: its own, and those only its previews have, where each preview that
// declares the name has a service of its own.
const servicesAnywhere = `SELECT id FROM services WHERE project_id = ?1 AND (id = ?2 OR name = ?2) AND deleting = 0
  UNION ALL SELECT id FROM preview_services WHERE project_id = ?1 AND (id = ?2 OR name = ?2)`

// ServiceAnywhere reports whether projectID or a preview of it has a service
// with this ID or name.
func (s *Store) ServiceAnywhere(projectID, idOrName string) (ok bool, err error) {
	err = s.db.QueryRow(`SELECT EXISTS (`+servicesAnywhere+`)`, projectID, idOrName).Scan(&ok)
	return ok, err
}

// OwnPreviewServices returns the services only preview previewID has.
func (s *Store) OwnPreviewServices(previewID string) ([]Service, error) {
	rows, err := s.db.Query(`SELECT `+previewServiceCols+` FROM preview_services WHERE preview_id = ? ORDER BY name`, previewID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []Service
	for rows.Next() {
		x, err := scanPreviewService(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// DropPreviewService forgets a service only a closed preview had, with its runs.
func (s *Store) DropPreviewService(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	for _, q := range []string{`DELETE FROM cron_runs WHERE service_id = ?`, `DELETE FROM preview_services WHERE id = ?`} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// EnvKeys returns the keys the project's services have a value for, set
// through the API or by its hanrel.yaml, by service ID and environment. Never
// a value.
func (s *Store) EnvKeys(projectID string) (map[string]map[string][]string, error) {
	rows, err := s.db.Query(`SELECT e.service_id, e.environment, e.key FROM (SELECT service_id, environment, key FROM env UNION SELECT service_id, environment, key FROM blueprint_env) e JOIN services s ON s.id = e.service_id WHERE s.project_id = ? ORDER BY e.key`, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := map[string]map[string][]string{}
	for rows.Next() {
		var id, environment, k string
		if err := rows.Scan(&id, &environment, &k); err != nil {
			return nil, err
		}
		if out[id] == nil {
			out[id] = map[string][]string{}
		}
		out[id][environment] = append(out[id][environment], k)
	}
	return out, rows.Err()
}
