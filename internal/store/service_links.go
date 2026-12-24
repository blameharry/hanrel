package store

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/blameharry/hanrel/internal/validate"
)

// ServiceLink gives a service one property of a service's address as the env
// var Key, from its next deploy on: in a preview, of the one in that preview.
type ServiceLink struct {
	Key      string  `json:"key"`
	Property string  `json:"property"`
	Service  Service `json:"service"`
	// Managed links are hanrel.yaml's: read only in the API.
	Managed bool `json:"managed"`
}

// DeclaredServiceLink names a property of a service of the same file.
type DeclaredServiceLink struct{ Service, Property string }

// What hanrel tells every service about itself. HANREL_URL would be the hanrel
// CLI's server.
const (
	EnvSelfName = "HANREL_ENV"         // EnvProduction or EnvPreview
	EnvSelfURL  = "HANREL_SERVICE_URL" // public services only
)

// CheckDatabaseKey refuses a database link under a name hanrel sets itself.
func CheckDatabaseKey(key string) error {
	if key == EnvSelfName || key == EnvSelfURL {
		return fmt.Errorf("%w: %s is what hanrel tells the service about itself; link the database under another name", validate.ErrInvalid, key)
	}
	return nil
}

// ErrReferenced means a service cannot go while others take its address.
var ErrReferenced = errors.New("other services take its address")

// CheckAddress reports whether a service of type typ has property: a public
// one its URL and host, a private one the host and port it has on the project
// network.
func CheckAddress(typ, property string) error {
	var has []string
	switch {
	case Public(typ):
		has = []string{"url", "host"}
	case typ == TypePrivate:
		has = []string{"host", "port", "hostport"}
	default:
		return fmt.Errorf("%w: a %s has no address", validate.ErrInvalid, typ)
	}
	if slices.Contains(has, property) {
		return nil
	}
	if property == "url" {
		return fmt.Errorf("%w: property: a private service has no public URL; use one of %s", validate.ErrInvalid, strings.Join(has, ", "))
	}
	return fmt.Errorf("%w: property: of a %s service it must be one of %s", validate.ErrInvalid, typ, strings.Join(has, ", "))
}

// ServiceAddresses returns the service links of a service by key.
func (s *Store) ServiceAddresses(serviceID string) ([]ServiceLink, error) {
	rows, err := s.db.Query(`SELECT key, property, target_id, managed != 0 FROM service_links WHERE service_id = ? ORDER BY key`, serviceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := []ServiceLink{}
	for rows.Next() {
		var l ServiceLink
		if err := rows.Scan(&l.Key, &l.Property, &l.Service.ID, &l.Managed); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Service, err = scanService(s.db.QueryRow(`SELECT `+serviceCols+` FROM services WHERE id = ?`, out[i].Service.ID)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SetServiceLink gives svc property of target's address as key, replacing what
// key was linked to. Both must belong to one project. A link hanrel.yaml set is
// ErrManaged.
func (s *Store) SetServiceLink(by Actor, svc, target Service, key, property string) error {
	if err := errors.Join(validate.EnvKey(key), CheckAddress(target.Type, property)); err != nil {
		return err
	}
	return s.write(by, svc.ProjectID, func(tx *sql.Tx) error {
		if err := errors.Join(inProject(tx, svc.ProjectID, svc.ID), inProject(tx, svc.ProjectID, target.ID)); err != nil {
			return err
		}
		if err := unmanaged(tx, svc.ID, key); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM database_links WHERE service_id = ? AND key = ?`, svc.ID, key); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO service_links (service_id, key, target_id, property) VALUES (?, ?, ?, ?)
ON CONFLICT (service_id, key) DO UPDATE SET target_id = excluded.target_id, property = excluded.property`, svc.ID, key, target.ID, property)
		return err
	})
}

// DeleteServiceLink removes the service link of svc's env var key, unless
// hanrel.yaml set it (ErrManaged).
func (s *Store) DeleteServiceLink(by Actor, svc Service, key string) error {
	return s.write(by, svc.ProjectID, func(tx *sql.Tx) error {
		if err := unmanaged(tx, svc.ID, key); err != nil {
			return err
		}
		return mustAffect(tx.Exec(`DELETE FROM service_links WHERE service_id = ? AND key = ?`, svc.ID, key))
	})
}

// applyServiceLinks makes a service's file links to services, whose IDs are
// ids by name, what d declares. Like a database link, one never overrides what
// someone set through the API for production: that is refused. One the API made
// first and the file repeats is the API's again when its line goes.
func applyServiceLinks(tx *sql.Tx, serviceID string, d Declared, ids map[string]string) error {
	if _, err := tx.Exec(`DELETE FROM service_links WHERE service_id = ? AND managed = ?`, serviceID, linkOfFile); err != nil {
		return err
	}
	repeated, err := keysWhere(tx, `SELECT key FROM service_links WHERE service_id = ? AND managed = ?`, serviceID, linkRepeated)
	if err != nil {
		return err
	}
	for _, key := range repeated {
		if _, ok := d.ServiceLinks[key]; ok {
			continue
		}
		if _, err := tx.Exec(`UPDATE service_links SET managed = 0 WHERE service_id = ? AND key = ?`, serviceID, key); err != nil {
			return err
		}
	}
	for _, key := range slices.Sorted(maps.Keys(d.ServiceLinks)) {
		l := d.ServiceLinks[key]
		var value, link bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM env WHERE service_id = ?1 AND environment = 'production' AND key = ?2 AND generated = 0),
  EXISTS (SELECT 1 FROM service_links WHERE service_id = ?1 AND key = ?2 AND managed = 0 AND (target_id != ?3 OR property != ?4))
  OR EXISTS (SELECT 1 FROM database_links WHERE service_id = ?1 AND key = ?2)`, serviceID, key, ids[l.Service], l.Property).Scan(&value, &link); err != nil {
			return err
		}
		if value {
			return fmt.Errorf("%w: the file takes %s from service %s, but it already has a value set through the API; to keep that one, mark the key sync: false", validate.ErrInvalid, key, l.Service)
		}
		if link {
			return fmt.Errorf("%w: the file takes %s from service %s, but the API linked it to something else; remove that link (hanrel env unlink or hanrel db unlink) or change the file", validate.ErrInvalid, key, l.Service)
		}
		if _, err := tx.Exec(`DELETE FROM env WHERE service_id = ? AND key = ? AND generated = 1`, serviceID, key); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO service_links (service_id, key, target_id, property, managed) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (service_id, key) DO UPDATE SET target_id = excluded.target_id, property = excluded.property,
  managed = CASE WHEN target_id = excluded.target_id AND property = excluded.property THEN ? ELSE excluded.managed END`,
			serviceID, key, ids[l.Service], l.Property, linkOfFile, linkRepeated); err != nil {
			return err
		}
	}
	return nil
}

// unreferenced is ErrReferenced, naming them, if other services take the
// address of service id.
func unreferenced(tx *sql.Tx, id string) error {
	var by string
	err := tx.QueryRow(`SELECT COALESCE(group_concat(s.name || ' (' || l.key || ')', ', '), '') FROM service_links l JOIN services s ON s.id = l.service_id
WHERE l.target_id = ?1 AND l.service_id != ?1`, id).Scan(&by)
	if err == nil && by != "" {
		return fmt.Errorf("%w: %s; remove those links first (hanrel env unlink)", ErrReferenced, by)
	}
	return err
}
