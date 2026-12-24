package store

import (
	"database/sql"
	"errors"
	"time"
)

// Run statuses.
const (
	RunRunning   = "running"
	RunSucceeded = "succeeded"
	RunFailed    = "failed"
)

// Run is one execution of a cron service: the image, env and config of the
// deploy that was live when it started. ExitCode is nil until the job's own
// exit is known (running, or it never started or was cut off).
type Run struct {
	ID         string     `json:"id"`
	ProjectID  string     `json:"projectId"`
	ServiceID  string     `json:"serviceId"`
	DeployID   string     `json:"deployId"`
	PreviewID  string     `json:"previewId"` // "" is production
	Trigger    string     `json:"trigger"`   // "schedule" or "manual"
	Status     string     `json:"status"`
	ExitCode   *int       `json:"exitCode"`
	Error      string     `json:"error"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
}

const runCols = `id, project_id, service_id, deploy_id, preview_id, trigger_kind, status, exit_code, error, started_at, finished_at`

func scanRun(row interface{ Scan(...any) error }) (Run, error) {
	var r Run
	var exit, finished sql.NullInt64
	var at int64
	if err := row.Scan(&r.ID, &r.ProjectID, &r.ServiceID, &r.DeployID, &r.PreviewID, &r.Trigger, &r.Status, &exit, &r.Error, &at, &finished); err != nil {
		return r, notFound(err)
	}
	r.StartedAt = time.Unix(0, at)
	if exit.Valid {
		n := int(exit.Int64)
		r.ExitCode = &n
	}
	if finished.Valid {
		t := time.Unix(0, finished.Int64)
		r.FinishedAt = &t
	}
	return r, nil
}

// CreateRun records a running run of dep.
func (s *Store) CreateRun(dep Deploy, trigger string) (Run, error) {
	r := Run{ID: newID("r_"), ProjectID: dep.ProjectID, ServiceID: dep.ServiceID, DeployID: dep.ID, PreviewID: dep.PreviewID, Trigger: trigger, Status: RunRunning, StartedAt: time.Now()}
	_, err := s.db.Exec(`INSERT INTO cron_runs (id, project_id, service_id, deploy_id, preview_id, trigger_kind, status, started_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.ProjectID, r.ServiceID, r.DeployID, r.PreviewID, r.Trigger, r.Status, r.StartedAt.UnixNano())
	return r, err
}

// FinishRun records how r ended: Status, ExitCode and Error.
func (s *Store) FinishRun(r Run) (Run, error) {
	if r.Status != RunSucceeded && r.Status != RunFailed {
		return r, errors.New("finish run: bad status")
	}
	now := time.Now()
	r.FinishedAt = &now
	return r, mustAffect(s.db.Exec(`UPDATE cron_runs SET status = ?, exit_code = ?, error = ?, finished_at = ? WHERE id = ?`, r.Status, r.ExitCode, r.Error, now.UnixNano(), r.ID))
}

// GetRun finds a run in any team: the caller checks its project.
func (s *Store) GetRun(id string) (Run, error) {
	return scanRun(s.db.QueryRow(`SELECT `+runCols+` FROM cron_runs WHERE id = ?`, id))
}

// ListRuns returns up to limit runs of a service, newest first, in production
// or in its previews (environment), or in both when that is ""; a negative
// limit returns all.
func (s *Store) ListRuns(serviceID, environment string, limit int) ([]Run, error) {
	return s.runs(`WHERE service_id = ?1 AND (?2 = '' OR (preview_id = '') = (?2 = 'production')) ORDER BY started_at DESC, rowid DESC LIMIT ?3`, serviceID, environment, limit)
}

// ListPreviewRuns returns up to limit runs in previews of a service of
// projectID (see servicesAnywhere), newest first.
func (s *Store) ListPreviewRuns(projectID, idOrName string, limit int) ([]Run, error) {
	return s.runs(`WHERE project_id = ?1 AND preview_id != '' AND service_id IN (`+servicesAnywhere+`) ORDER BY started_at DESC, rowid DESC LIMIT ?3`, projectID, idOrName, limit)
}

// RunningRuns returns the runs recorded as running, across all teams.
func (s *Store) RunningRuns() ([]Run, error) { return s.runs(`WHERE status = 'running'`) }

func (s *Store) runs(query string, args ...any) ([]Run, error) {
	rows, err := s.db.Query(`SELECT `+runCols+` FROM cron_runs `+query, args...) //nolint:gosec // runCols and every query passed here are constants; values are bound as args
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := []Run{}
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteRun drops a run from the history.
func (s *Store) DeleteRun(id string) error {
	_, err := s.db.Exec(`DELETE FROM cron_runs WHERE id = ?`, id)
	return err
}

// LiveCronDeploys returns the live deploy of every cron service, in
// production and in each preview it runs in, across all teams, for the
// scheduler.
func (s *Store) LiveCronDeploys() ([]Deploy, error) {
	return s.deploys(`WHERE status = 'live' AND service_id IN (SELECT id FROM services WHERE type = 'cron' UNION ALL SELECT id FROM preview_services WHERE type = 'cron') ORDER BY created_at`)
}
