package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/blameharry/hanrel/internal/secrets"
)

// Webhook is where a team's alerts go. Its URL is a secret: whoever has it can
// write to the team's channel. It is sealed and never part of the JSON.
type Webhook struct {
	ID       string   `json:"id"`
	TeamID   string   `json:"-"`
	Name     string   `json:"name"`
	Format   string   `json:"format"` // "discord", "slack" or "json"
	Host     string   `json:"host"`
	URL      []byte   `json:"-"` // sealed
	Kinds    []string `json:"kinds"`
	Previews bool     `json:"previews"`
	// SentAt is the last message it took. Error is why it did not take the last
	// one, at FailedAt; "" once it takes one again.
	CreatedAt time.Time  `json:"createdAt"`
	SentAt    *time.Time `json:"sentAt"`
	FailedAt  *time.Time `json:"failedAt"`
	Error     string     `json:"error"`

	kinds    map[string]int64 // since when each is on
	previews int64
}

// Wants reports whether w is told of a, and whether that is news to it: a was
// not open before w was made or told to look.
func (w Webhook) Wants(a Alert) (wants, news bool) {
	from, ok := w.kinds[a.Kind]
	if !ok || a.TeamID != w.TeamID || (a.Preview && w.previews == 0) {
		return false, false
	}
	if a.Preview {
		from = max(from, w.previews)
	}
	return true, a.Since.UnixNano() > from
}

// MaxWebhooks is how many a team may have.
const MaxWebhooks = 10

// ErrTooManyWebhooks refuses one more.
var ErrTooManyWebhooks = fmt.Errorf("a team can have %d webhooks", MaxWebhooks)

// ErrSameWebhook refuses a second webhook with the same URL, which would get
// every message twice.
var ErrSameWebhook = errors.New("the team has a webhook with this URL already")

const webhookCols = `id, team_id, name, format, host, url, kinds, previews, created_at, sent_at, failed_at, error`

func scanWebhook(row interface{ Scan(...any) error }) (Webhook, error) {
	var w Webhook
	var kinds string
	var created, sent, failed int64
	if err := row.Scan(&w.ID, &w.TeamID, &w.Name, &w.Format, &w.Host, &w.URL, &kinds, &w.previews, &created, &sent, &failed, &w.Error); err != nil {
		return w, notFound(err)
	}
	if err := json.Unmarshal([]byte(kinds), &w.kinds); err != nil {
		return w, fmt.Errorf("webhook kinds: %w", err)
	}
	w.Kinds, w.Previews = slices.Sorted(maps.Keys(w.kinds)), w.previews != 0
	if w.Kinds == nil {
		w.Kinds = []string{}
	}
	w.CreatedAt, w.SentAt, w.FailedAt = time.Unix(0, created), optionalTime(sent), optionalTime(failed)
	return w, nil
}

func queryWebhooks(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, where string, args ...any) ([]Webhook, error) {
	rows, err := q.Query(`SELECT `+webhookCols+` FROM webhooks `+where, args...) //nolint:gosec // constants; values are bound as args
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := []Webhook{}
	for rows.Next() {
		w, err := scanWebhook(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// Webhooks returns a team's webhooks, or with "" those of every team.
func (s *Store) Webhooks(teamID string) ([]Webhook, error) {
	return queryWebhooks(s.db, `WHERE ?1 = '' OR team_id = ?1 ORDER BY created_at, rowid`, teamID)
}

// Webhook finds a webhook of the team by ID.
func (s *Store) Webhook(teamID, id string) (Webhook, error) {
	return scanWebhook(s.db.QueryRow(`SELECT `+webhookCols+` FROM webhooks WHERE team_id = ? AND id = ?`, teamID, id))
}

// SaveWebhook makes a webhook of the actor's team, or with an ID changes that
// one: its Name, Format, Kinds and Previews, and Host and the URL unless url is
// "". It returns how many alerts it wants are open already: it is not told of
// those.
func (s *Store) SaveWebhook(by Actor, key []byte, w Webhook, url string) (Webhook, int, error) {
	open := 0
	err := s.as(by, func(tx *sql.Tx) error {
		all, err := queryWebhooks(tx, `WHERE team_id = ?`, by.TeamID)
		if err != nil {
			return err
		}
		t := now()
		old := Webhook{TeamID: by.TeamID, CreatedAt: time.Unix(0, t)}
		if w.ID != "" {
			i := slices.IndexFunc(all, func(x Webhook) bool { return x.ID == w.ID })
			if i < 0 {
				return ErrNotFound
			}
			old = all[i]
		} else if len(all) >= MaxWebhooks {
			return ErrTooManyWebhooks
		}
		w.TeamID, w.CreatedAt, w.SentAt, w.FailedAt, w.Error = old.TeamID, old.CreatedAt, old.SentAt, old.FailedAt, old.Error
		if url == "" {
			w.URL, w.Host = old.URL, old.Host
		} else {
			for _, x := range all {
				if is, err := secrets.Open(key, x.URL); err != nil {
					return fmt.Errorf("webhook URL: %w", err)
				} else if x.ID != w.ID && string(is) == url {
					return ErrSameWebhook
				}
			}
			if w.URL, err = secrets.Seal(key, []byte(url)); err != nil {
				return fmt.Errorf("seal: %w", err)
			}
			w.FailedAt, w.Error = nil, ""
		}
		w.kinds, w.previews = map[string]int64{}, 0
		for _, k := range w.Kinds {
			if w.kinds[k] = old.kinds[k]; w.kinds[k] == 0 {
				w.kinds[k] = t
			}
		}
		if w.Previews {
			if w.previews = old.previews; w.previews == 0 {
				w.previews = t
			}
		}
		kinds, err := json.Marshal(w.kinds)
		if err != nil {
			return err
		}
		if w.ID == "" {
			w.ID = newID("wh_")
			_, err = tx.Exec(`INSERT INTO webhooks (id, team_id, name, format, host, url, kinds, previews, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				w.ID, w.TeamID, w.Name, w.Format, w.Host, w.URL, string(kinds), w.previews, w.CreatedAt.UnixNano())
		} else {
			_, err = tx.Exec(`UPDATE webhooks SET name = ?1, format = ?2, host = ?3, url = ?4, kinds = ?5, previews = ?6,
  failed_at = CASE WHEN ?7 THEN 0 ELSE failed_at END, error = CASE WHEN ?7 THEN '' ELSE error END WHERE id = ?8`,
				w.Name, w.Format, w.Host, w.URL, string(kinds), w.previews, url != "", w.ID)
		}
		if err != nil {
			return err
		}
		as, err := queryAlerts(tx, `WHERE team_id = ? AND closed_at = 0 AND NOT EXISTS (SELECT 1 FROM alerts_sent s WHERE s.key = alerts.key AND s.webhook_id = ? AND s.since = alerts.since)`, w.TeamID, w.ID)
		for _, a := range as {
			if wants, news := w.Wants(a); wants && !news {
				open++
			}
		}
		return err
	})
	return w, open, err
}

// DeleteWebhook deletes a webhook of the actor's team.
func (s *Store) DeleteWebhook(by Actor, id string) error {
	return s.as(by, func(tx *sql.Tx) error {
		return mustAffect(tx.Exec(`DELETE FROM webhooks WHERE id = ? AND team_id = ?`, id, by.TeamID))
	})
}

// WebhookFailed records why w, as it was read, took no message.
func (s *Store) WebhookFailed(w Webhook, why string) error {
	_, err := s.db.Exec(`UPDATE webhooks SET failed_at = ?, error = ? WHERE id = ? AND url = ?`, now(), why, w.ID, w.URL)
	return err
}

// Alert is something that is wrong, or with ClosedAt was.
type Alert struct {
	Key, TeamID, ProjectID       string
	Kind                         string
	Preview                      bool
	Title, Subject, Reason, Path string
	Since, LastAt                time.Time
	Count                        int
	GoneAt, ClosedAt             *time.Time
	Returns                      int
}

// Sent is what a webhook was last told of an alert: see the table.
type Sent struct {
	WebhookID, Key string
	Since, At      time.Time
	Closed, Old    bool
}

func queryAlerts(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, where string, args ...any) ([]Alert, error) {
	rows, err := q.Query(`SELECT key, team_id, project_id, kind, preview, title, subject, reason, path, since, last_at, count, gone_at, closed_at, returns FROM alerts `+where, args...) //nolint:gosec // constants; values are bound as args
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []Alert
	for rows.Next() {
		var a Alert
		var since, last, gone, closed int64
		if err := rows.Scan(&a.Key, &a.TeamID, &a.ProjectID, &a.Kind, &a.Preview, &a.Title, &a.Subject, &a.Reason, &a.Path, &since, &last, &a.Count, &gone, &closed, &a.Returns); err != nil {
			return nil, err
		}
		a.Since, a.LastAt, a.GoneAt, a.ClosedAt = time.Unix(0, since), time.Unix(0, last), optionalTime(gone), optionalTime(closed)
		out = append(out, a)
	}
	return out, rows.Err()
}

// Alerts returns the alerts of every team, the oldest first.
func (s *Store) Alerts() ([]Alert, error) { return queryAlerts(s.db, `ORDER BY since, key`) }

// ChangeAlerts writes and deletes alerts in one step.
func (s *Store) ChangeAlerts(put []Alert, drop []string) error {
	if len(put)+len(drop) == 0 {
		return nil
	}
	return s.tx(func(tx *sql.Tx) error {
		for _, k := range drop {
			if _, err := tx.Exec(`DELETE FROM alerts WHERE key = ?`, k); err != nil {
				return err
			}
		}
		for _, a := range put {
			if _, err := tx.Exec(`INSERT INTO alerts (key, team_id, project_id, kind, preview, title, subject, reason, path, since, last_at, count, gone_at, closed_at, returns) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (key) DO UPDATE SET title = excluded.title, subject = excluded.subject, reason = excluded.reason, path = excluded.path, since = excluded.since, last_at = excluded.last_at, count = excluded.count,
  gone_at = excluded.gone_at, closed_at = excluded.closed_at, returns = excluded.returns`,
				a.Key, a.TeamID, a.ProjectID, a.Kind, a.Preview, a.Title, a.Subject, a.Reason, a.Path, a.Since.UnixNano(), a.LastAt.UnixNano(), a.Count, nanos(a.GoneAt), nanos(a.ClosedAt), a.Returns); err != nil {
				return err
			}
		}
		return nil
	})
}

func nanos(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.UnixNano()
}

// AlertsSent returns what every webhook was told.
func (s *Store) AlertsSent() ([]Sent, error) {
	rows, err := s.db.Query(`SELECT webhook_id, key, since, at, closed, old FROM alerts_sent`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []Sent
	for rows.Next() {
		var x Sent
		var since, at int64
		if err := rows.Scan(&x.WebhookID, &x.Key, &since, &at, &x.Closed, &x.Old); err != nil {
			return nil, err
		}
		x.Since, x.At = time.Unix(0, since), time.Unix(0, at)
		out = append(out, x)
	}
	return out, rows.Err()
}

// RecordSent records what a webhook was told. took is whether it was sent a
// message, which it took. A webhook or alert that is gone meanwhile is left out.
func (s *Store) RecordSent(webhookID string, all []Sent, took bool) error {
	return s.tx(func(tx *sql.Tx) error {
		if took {
			if _, err := tx.Exec(`UPDATE webhooks SET sent_at = ?, failed_at = 0, error = '' WHERE id = ?`, now(), webhookID); err != nil {
				return err
			}
		}
		for _, x := range all {
			if _, err := tx.Exec(`INSERT INTO alerts_sent (webhook_id, key, since, at, closed, old)
SELECT ?1, ?2, ?3, ?4, ?5, ?6 WHERE EXISTS (SELECT 1 FROM webhooks WHERE id = ?1) AND EXISTS (SELECT 1 FROM alerts WHERE key = ?2)
ON CONFLICT (webhook_id, key) DO UPDATE SET since = excluded.since, at = excluded.at, closed = excluded.closed, old = excluded.old`,
				webhookID, x.Key, x.Since.UnixNano(), x.At.UnixNano(), x.Closed, x.Old); err != nil {
				return err
			}
		}
		return nil
	})
}

// ---- what is on record of everything that can go wrong ----

// Outcome is how a deploy, a run or a backup went. ID is "" if there is none.
type Outcome struct {
	ID, Status, Error string
	At                time.Time
}

// ServiceState is what is on record of a service, in production or in one
// active preview.
type ServiceState struct {
	TeamID, ProjectID, Project string
	ServiceID, Service, Type   string
	PreviewID, Branch          string
	// Latest is its newest deploy, without those a newer push took the place of
	// before they began. Run is the newest finished run of a cron service.
	Latest, Run Outcome
	LiveID      string // "": no version of it is live
	Restarts    Restarts
}

// ServiceStates returns that of every service, but for what is being deleted.
func (s *Store) ServiceStates() ([]ServiceState, error) {
	rows, err := s.db.Query(`WITH slots AS (
  SELECT id AS service_id, project_id, name, type, '' AS preview_id, '' AS branch FROM services WHERE deleting = 0
  UNION ALL
  SELECT s.id, s.project_id, s.name, s.type, v.id, v.branch FROM previews v
    JOIN (SELECT id, project_id, name, type, '' AS only_in FROM services WHERE deleting = 0 UNION ALL SELECT id, project_id, name, type, preview_id FROM preview_services) s
      ON s.project_id = v.project_id AND s.only_in IN ('', v.id)
    WHERE v.state = 'active')
SELECT p.team_id, p.id, p.name, x.service_id, x.name, x.type, x.preview_id, x.branch,
  COALESCE(d.id, ''), COALESCE(d.status, ''), COALESCE(d.error, ''), COALESCE(MAX(d.finished_at, d.created_at), 0),
  COALESCE(r.id, ''), COALESCE(r.status, ''), COALESCE(r.error, ''), COALESCE(r.finished_at, r.started_at, 0),
  COALESCE(l.id, ''), COALESCE(l.restarts, 0), COALESCE(l.restarted_at, 0), COALESCE(l.restart_reason, '')
FROM slots x JOIN projects p ON p.id = x.project_id AND p.deleting = 0
LEFT JOIN deploys d ON d.rowid = (SELECT y.rowid FROM deploys y WHERE y.service_id = x.service_id AND y.preview_id = x.preview_id
  AND NOT (y.status = 'failed' AND (y.error LIKE 'superseded by %' OR y.error LIKE 'cancelled: %')) ORDER BY y.created_at DESC, y.rowid DESC LIMIT 1)
LEFT JOIN deploys l ON l.rowid = (SELECT y.rowid FROM deploys y WHERE y.service_id = x.service_id AND y.preview_id = x.preview_id AND y.status = 'live' ORDER BY y.created_at DESC, y.rowid DESC LIMIT 1)
LEFT JOIN cron_runs r ON x.type = 'cron' AND r.rowid = (SELECT y.rowid FROM cron_runs y WHERE y.service_id = x.service_id AND y.preview_id = x.preview_id AND y.status != 'running' ORDER BY y.started_at DESC, y.rowid DESC LIMIT 1)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []ServiceState
	for rows.Next() {
		var x ServiceState
		var deployed, ran, restarted int64
		if err := rows.Scan(&x.TeamID, &x.ProjectID, &x.Project, &x.ServiceID, &x.Service, &x.Type, &x.PreviewID, &x.Branch,
			&x.Latest.ID, &x.Latest.Status, &x.Latest.Error, &deployed, &x.Run.ID, &x.Run.Status, &x.Run.Error, &ran,
			&x.LiveID, &x.Restarts.Count, &restarted, &x.Restarts.Reason); err != nil {
			return nil, err
		}
		x.Latest.At, x.Run.At, x.Restarts.At = time.Unix(0, deployed), time.Unix(0, ran), time.Unix(0, restarted)
		out = append(out, x)
	}
	return out, rows.Err()
}

// DatabaseState is what is on record of a database.
type DatabaseState struct {
	TeamID, ProjectID, Project string
	ID, Name, Status, Error    string
	Restarts                   Restarts
	// Backup is its newest scheduled backup. With Bucket the project has one,
	// and the backup is not Copied there until it is.
	Backup         Outcome
	Bucket, Copied bool
}

// DatabaseStates returns that of every database, but for what is being deleted.
func (s *Store) DatabaseStates() ([]DatabaseState, error) {
	rows, err := s.db.Query(`SELECT p.team_id, p.id, p.name, d.id, d.name, d.status, d.error, d.restarts, d.restarted_at, d.restart_reason,
  COALESCE(b.id, ''), COALESCE(b.status, ''), COALESCE(b.error, ''), COALESCE(b.finished_at, b.started_at, 0), COALESCE(b.remote, '') != '',
  EXISTS (SELECT 1 FROM backup_targets t WHERE t.project_id = p.id)
FROM databases d JOIN projects p ON p.id = d.project_id AND p.deleting = 0
LEFT JOIN backups b ON b.rowid = (SELECT y.rowid FROM backups y WHERE y.project_id = p.id AND y.database_id = d.id AND y.kind = 'scheduled' AND y.error != 'being deleted' ORDER BY y.started_at DESC, y.rowid DESC LIMIT 1)
WHERE d.status != 'deleting'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []DatabaseState
	for rows.Next() {
		var x DatabaseState
		var restarted, saved int64
		if err := rows.Scan(&x.TeamID, &x.ProjectID, &x.Project, &x.ID, &x.Name, &x.Status, &x.Error, &x.Restarts.Count, &restarted, &x.Restarts.Reason,
			&x.Backup.ID, &x.Backup.Status, &x.Backup.Error, &saved, &x.Copied, &x.Bucket); err != nil {
			return nil, err
		}
		x.Restarts.At, x.Backup.At = time.Unix(0, restarted), time.Unix(0, saved)
		out = append(out, x)
	}
	return out, rows.Err()
}

// RecordDatabaseRestarts is RecordRestarts for a database.
func (s *Store) RecordDatabaseRestarts(id string, r Restarts) error {
	_, err := s.db.Exec(`UPDATE databases SET restarts = restarts + ?1, restarted_at = ?2, restart_reason = ?3 WHERE id = ?4 AND restarted_at < ?2`, r.Count, r.At.UnixNano(), r.Reason, id)
	return err
}
