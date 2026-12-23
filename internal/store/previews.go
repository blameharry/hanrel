package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrHostTaken means a preview host is already held by another preview,
// deploy or project. Hosts are never reassigned.
var ErrHostTaken = errors.New("host taken")

// Preview is one branch (PR 0) or pull request of a project. Label is the
// first label of its branch or PR host. State is "active", "stopped" or "closed".
type Preview struct {
	ID          string    `json:"id"`
	ProjectID   string    `json:"projectId"`
	Branch      string    `json:"branch"`
	Label       string    `json:"label"`
	HeadSHA     string    `json:"headSha"`
	ApprovedSHA string    `json:"approvedSha"`
	ApprovedBy  string    `json:"approvedBy"`
	State       string    `json:"state"`
	PR          int       `json:"pr"`
	Fork        bool      `json:"fork"`
	CheckRunID  int64     `json:"checkRunId"`
	CommentID   int64     `json:"commentId"`
	LastPushAt  time.Time `json:"lastPushAt"`
	CreatedAt   time.Time `json:"createdAt"`
}

// Route is one claimed host label: a preview's branch or PR host
// (DeployID "") or a deploy's per-push host.
type Route struct {
	Host, ProjectID, PreviewID, DeployID string
}

const previewCols = `v.id, v.project_id, v.branch, v.pr, v.fork, v.label, v.head_sha, v.approved_sha, v.approved_by, v.check_run_id, v.comment_id, v.state, v.last_push_at, v.created_at`

func scanPreview(row interface{ Scan(...any) error }) (Preview, error) {
	var p Preview
	var push, at int64
	err := row.Scan(&p.ID, &p.ProjectID, &p.Branch, &p.PR, &p.Fork, &p.Label, &p.HeadSHA, &p.ApprovedSHA, &p.ApprovedBy, &p.CheckRunID, &p.CommentID, &p.State, &push, &at)
	p.LastPushAt, p.CreatedAt = time.Unix(0, push), time.Unix(0, at)
	return p, notFound(err)
}

type querier interface {
	QueryRow(query string, args ...any) *sql.Row
	Exec(query string, args ...any) (sql.Result, error)
}

// claim inserts r unless its host is a service's production host (only a
// legacy project name can have a preview form) or already claimed by anything but exactly r. It never updates a row.
func claim(q querier, r Route) error {
	if r.Host == "" || r.ProjectID == "" {
		return errors.New("route: host and project required")
	}
	var named bool
	if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM services WHERE host = ?)`, r.Host).Scan(&named); err != nil {
		return err
	}
	if named {
		return fmt.Errorf("%w: %s is a production host", ErrHostTaken, r.Host)
	}
	var got Route
	err := q.QueryRow(`SELECT host, project_id, preview_id, deploy_id FROM routes WHERE host = ?`, r.Host).Scan(&got.Host, &got.ProjectID, &got.PreviewID, &got.DeployID)
	switch {
	case err == nil && got == r:
		return nil
	case err == nil:
		return fmt.Errorf("%w: %s", ErrHostTaken, r.Host)
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	// A plain insert: a concurrent claim of the same host fails on the
	// primary key instead of overwriting.
	_, err = q.Exec(`INSERT INTO routes (host, project_id, preview_id, deploy_id) VALUES (?, ?, ?, ?)`, r.Host, r.ProjectID, r.PreviewID, r.DeployID)
	return err
}

// ClaimRoute claims a per-push host for r.DeployID (see claim).
func (s *Store) ClaimRoute(r Route) error { return claim(s.db, r) }

// Route returns the claim on host.
func (s *Store) Route(host string) (Route, error) {
	var r Route
	err := s.db.QueryRow(`SELECT host, project_id, preview_id, deploy_id FROM routes WHERE host = ?`, host).Scan(&r.Host, &r.ProjectID, &r.PreviewID, &r.DeployID)
	return r, notFound(err)
}

// DeployRoutes returns every per-push host claim, for Restore.
func (s *Store) DeployRoutes() ([]Route, error) {
	rows, err := s.db.Query(`SELECT host, project_id, preview_id, deploy_id FROM routes WHERE deploy_id != '' ORDER BY host`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []Route
	for rows.Next() {
		var r Route
		if err := rows.Scan(&r.Host, &r.ProjectID, &r.PreviewID, &r.DeployID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// EnsurePreview returns the preview of (ProjectID, Branch, PR, Fork),
// creating it active with p.Label claimed as its host in the same
// transaction. A label held by another preview, deploy or project fails with
// ErrHostTaken and creates nothing.
func (s *Store) EnsurePreview(p Preview) (Preview, error) {
	if p.Label == "" || p.Branch == "" {
		return Preview{}, errors.New("preview: branch and label required")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Preview{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	t := now()
	// Write first, so the transaction holds the write lock before it reads.
	if _, err := tx.Exec(`INSERT INTO previews (id, project_id, branch, pr, fork, label, state, last_push_at, created_at) VALUES (?, ?, ?, ?, ?, ?, 'active', ?, ?)
ON CONFLICT (project_id, branch, pr, fork) DO NOTHING`, newID("pv_"), p.ProjectID, p.Branch, p.PR, p.Fork, p.Label, t, t); err != nil {
		return Preview{}, fmt.Errorf("create preview: %w", err)
	}
	got, err := scanPreview(tx.QueryRow(`SELECT `+previewCols+` FROM previews v WHERE v.project_id = ? AND v.branch = ? AND v.pr = ? AND v.fork = ?`, p.ProjectID, p.Branch, p.PR, p.Fork))
	if err != nil {
		return Preview{}, err
	}
	if err := claim(tx, Route{Host: got.Label, ProjectID: got.ProjectID, PreviewID: got.ID}); err != nil {
		return Preview{}, err
	}
	return got, tx.Commit()
}

// GetPreview finds a preview by ID inside teamID and project (ID or name) only.
func (s *Store) GetPreview(teamID, project, id string) (Preview, error) {
	return scanPreview(s.db.QueryRow(`SELECT `+previewCols+` FROM previews v JOIN projects p ON p.id = v.project_id
WHERE v.id = ? AND p.team_id = ? AND (p.id = ? OR p.name = ?)`, id, teamID, project, project))
}

// PreviewByBranch returns a project's same repo branch preview.
func (s *Store) PreviewByBranch(projectID, branch string) (Preview, error) {
	return scanPreview(s.db.QueryRow(`SELECT `+previewCols+` FROM previews v WHERE v.project_id = ? AND v.branch = ? AND v.pr = 0 AND v.fork = 0`, projectID, branch))
}

// PreviewByPR returns a project's preview of pull request pr.
func (s *Store) PreviewByPR(projectID string, pr int, fork bool) (Preview, error) {
	return scanPreview(s.db.QueryRow(`SELECT `+previewCols+` FROM previews v WHERE v.project_id = ? AND v.pr = ? AND v.fork = ?`, projectID, pr, fork))
}

// ListPreviews returns a project's previews, newest push first.
func (s *Store) ListPreviews(projectID string) ([]Preview, error) {
	rows, err := s.db.Query(`SELECT `+previewCols+` FROM previews v WHERE v.project_id = ? ORDER BY v.last_push_at DESC, v.rowid DESC`, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []Preview
	for rows.Next() {
		p, err := scanPreview(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpdatePreview overwrites the mutable fields of preview p.ID. Its project,
// branch, PR, fork and label never change, and neither does its state: a
// stale copy written back must never revive a stopped or closed preview
// (ActivatePreview and RetirePreview change it).
func (s *Store) UpdatePreview(p Preview) error {
	return mustAffect(s.db.Exec(`UPDATE previews SET head_sha = ?, approved_sha = ?, approved_by = ?, check_run_id = ?, comment_id = ?, last_push_at = ? WHERE id = ?`,
		p.HeadSHA, p.ApprovedSHA, p.ApprovedBy, p.CheckRunID, p.CommentID, p.LastPushAt.UnixNano(), p.ID))
}

// PreviewByID returns a preview in any team. Callers act for the box (the
// deployer, GitHub events), never for a token.
func (s *Store) PreviewByID(id string) (Preview, error) {
	return scanPreview(s.db.QueryRow(`SELECT `+previewCols+` FROM previews v WHERE v.id = ?`, id))
}

// ActivatePreview makes a preview active again, for a new push.
func (s *Store) ActivatePreview(id string) error {
	return mustAffect(s.db.Exec(`UPDATE previews SET state = 'active' WHERE id = ?`, id))
}

// RetirePreview makes preview id state ("stopped" or "closed"; closed is
// never downgraded to stopped), retires its live deploy and drops the claims
// of its per-push hosts, in one transaction. The claim of its branch or PR
// host stays, so no other preview can ever take that host; production's and
// other previews' routes are never touched.
func (s *Store) RetirePreview(id, state string) error {
	if state != "stopped" && state != "closed" {
		return fmt.Errorf("retire preview: bad state %q", state)
	}
	return s.tx(func(tx *sql.Tx) error { return retirePreview(tx, id, state) })
}

func retirePreview(tx *sql.Tx, id, state string) error {
	if _, err := tx.Exec(`UPDATE previews SET state = ? WHERE id = ? AND (state = 'active' OR ? = 'closed')`, state, id, state); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE deploys SET status = 'superseded' WHERE preview_id = ? AND status = 'live'`, id); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM routes WHERE preview_id = ? AND deploy_id != ''`, id)
	return err
}

// ClosePreview is RetirePreview to "closed" for by, in a project by reaches.
func (s *Store) ClosePreview(by Actor, projectID, id string) error {
	return s.write(by, projectID, func(tx *sql.Tx) error { return closePreview(tx, projectID, id) })
}

// ClosePreviewForBox is ClosePreview in any team's project. by is checked as an
// owner of its own team; the caller has checked that this team owns the box.
func (s *Store) ClosePreviewForBox(by Actor, projectID, id string) error {
	return s.tx(func(tx *sql.Tx) error {
		if err := by.check(tx); err != nil {
			return err
		}
		return closePreview(tx, projectID, id)
	})
}

func closePreview(tx *sql.Tx, projectID, id string) error {
	var deleting bool
	if err := tx.QueryRow(`SELECT p.deleting != 0 FROM previews v JOIN projects p ON p.id = v.project_id WHERE v.id = ? AND p.id = ?`, id, projectID).Scan(&deleting); err != nil {
		return notFound(err)
	}
	if deleting {
		return ErrProjectDeleting
	}
	return retirePreview(tx, id, "closed")
}

// LivePreviewDeploy returns the newest live deploy of a preview, whatever its
// service.
func (s *Store) LivePreviewDeploy(previewID string) (Deploy, error) {
	if previewID == "" {
		return Deploy{}, ErrNotFound
	}
	d, err := scanDeploy(s.db.QueryRow(`SELECT `+deployCols+` FROM deploys WHERE preview_id = ? AND status = 'live' ORDER BY created_at DESC, rowid DESC LIMIT 1`, previewID))
	return d, notFound(err)
}

// SettleRetired retires what went live in preview id since RetirePreview, if
// the preview is still stopped or closed, and returns its state. It never
// changes the state: a push may have made the preview active again, and then
// nothing of it is touched.
func (s *Store) SettleRetired(id string) (state string, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if err := tx.QueryRow(`SELECT state FROM previews WHERE id = ?`, id).Scan(&state); err != nil {
		return "", notFound(err)
	}
	if state == "active" {
		return state, nil
	}
	for _, q := range []string{
		`UPDATE deploys SET status = 'superseded' WHERE preview_id = ? AND status = 'live'`,
		`DELETE FROM routes WHERE preview_id = ? AND deploy_id != ''`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return "", err
		}
	}
	return state, tx.Commit()
}

// SupersedeSlot retires a service's live deploy in one preview.
func (s *Store) SupersedeSlot(serviceID, previewID string) error {
	_, err := s.db.Exec(`UPDATE deploys SET status = 'superseded' WHERE service_id = ? AND preview_id = ? AND status = 'live'`, serviceID, previewID)
	return err
}

// DropServiceRoutes frees the hosts a service that is being deleted claimed in
// one preview: its branch host (label) and those of its deploys. Its routes
// must be gone from the router already.
func (s *Store) DropServiceRoutes(serviceID, previewID, label string) error {
	_, err := s.db.Exec(`DELETE FROM routes WHERE preview_id = ? AND ((deploy_id = '' AND host = ?) OR deploy_id IN (SELECT id FROM deploys WHERE service_id = ? AND preview_id = ?))`, previewID, label, serviceID, previewID)
	return err
}

// PreviewPR is a pull request a preview serves, with hanrel's comment on it
// (CommentID 0: not posted yet).
type PreviewPR struct {
	PR        int   `json:"pr"`
	CommentID int64 `json:"-"`
	Open      bool  `json:"open"`
}

// OpenPreviewPR records pr open on previewID and returns its row (a
// reopened PR keeps its comment).
func (s *Store) OpenPreviewPR(previewID string, pr int) (PreviewPR, error) {
	if previewID == "" || pr <= 0 {
		return PreviewPR{}, errors.New("preview pr: preview and a positive PR number required")
	}
	if _, err := s.db.Exec(`INSERT INTO preview_prs (preview_id, pr) VALUES (?, ?) ON CONFLICT (preview_id, pr) DO UPDATE SET open = 1`, previewID, pr); err != nil {
		return PreviewPR{}, err
	}
	out := PreviewPR{PR: pr}
	err := s.db.QueryRow(`SELECT comment_id, open FROM preview_prs WHERE preview_id = ? AND pr = ?`, previewID, pr).Scan(&out.CommentID, &out.Open)
	return out, err
}

// SetPreviewPRComment records the comment hanrel posted on pr.
func (s *Store) SetPreviewPRComment(previewID string, pr int, commentID int64) error {
	return mustAffect(s.db.Exec(`UPDATE preview_prs SET comment_id = ? WHERE preview_id = ? AND pr = ?`, commentID, previewID, pr))
}

// ClosePreviewPR marks pr closed; an unknown PR is not an error.
func (s *Store) ClosePreviewPR(previewID string, pr int) error {
	_, err := s.db.Exec(`UPDATE preview_prs SET open = 0 WHERE preview_id = ? AND pr = ?`, previewID, pr)
	return err
}

// PreviewPRs returns the PRs of a preview, by number.
func (s *Store) PreviewPRs(previewID string) ([]PreviewPR, error) {
	rows, err := s.db.Query(`SELECT pr, comment_id, open FROM preview_prs WHERE preview_id = ? ORDER BY pr`, previewID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var out []PreviewPR
	for rows.Next() {
		var x PreviewPR
		if err := rows.Scan(&x.PR, &x.CommentID, &x.Open); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}
