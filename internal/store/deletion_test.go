package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// Backups of a database made before projects could be deleted lose their key
// to projects and nothing else.
func TestBackupMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hanrel.db")
	old, err := sql.Open("sqlite", "file:"+path)
	require(t, err == nil, "open raw: %v", err)
	_, err = old.Exec(mainSchema + `
CREATE TABLE backups (
  id TEXT PRIMARY KEY, project_id TEXT NOT NULL REFERENCES projects(id), database_id TEXT NOT NULL, database_name TEXT NOT NULL,
  engine TEXT NOT NULL, version TEXT NOT NULL, kind TEXT NOT NULL, status TEXT NOT NULL, error TEXT NOT NULL DEFAULT '',
  size INTEGER NOT NULL DEFAULT 0, sha256 TEXT NOT NULL DEFAULT '', local INTEGER NOT NULL DEFAULT 0, remote TEXT NOT NULL DEFAULT '',
  settings BLOB, started_at INTEGER NOT NULL, finished_at INTEGER);
CREATE INDEX backups_project ON backups(project_id, database_id, started_at);
CREATE TABLE backup_targets (
  project_id TEXT PRIMARY KEY REFERENCES projects(id), endpoint TEXT NOT NULL, region TEXT NOT NULL, bucket TEXT NOT NULL,
  prefix TEXT NOT NULL, access_key TEXT NOT NULL, secret BLOB NOT NULL);
INSERT INTO teams VALUES ('default', 'default', 1);
INSERT INTO projects (id, team_id, name, repo_url, branch, created_at) VALUES ('p_a', 'default', 'shop', 'https://github.com/a/b', 'main', 1);
INSERT INTO backups VALUES ('bk_a', 'p_a', 'db_a', 'main', 'postgres', '18', 'final', 'done', '', 7, 'ab', 1, 'https://b/x', x'0102', 5, 6);
INSERT INTO backup_targets VALUES ('p_a', 'https://b', 'r', 'b', 'p', 'AK', x'03');`)
	require(t, err == nil && old.Close() == nil, "old database: %v", err)
	for range 2 { // the second open finds the database migrated already
		s, err := Open(path)
		require(t, err == nil, "open: %v", err)
		var keys, index int
		err = s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM pragma_foreign_key_list('backups')) + (SELECT COUNT(*) FROM pragma_foreign_key_list('backup_targets')), (SELECT COUNT(*) FROM pragma_index_list('backups') WHERE name = 'backups_project')`).Scan(&keys, &index)
		require(t, err == nil && keys == 0 && index == 1, "%d keys, %d index: %v", keys, index, err)
		b, err := s.GetBackup("p_a", "bk_a")
		require(t, err == nil && b.Size == 7 && b.Remote == "https://b/x" && len(b.Settings) == 2 && b.FinishedAt != nil, "backup: %+v %v", b, err)
		tg, err := s.GetBackupTarget("p_a")
		require(t, err == nil && tg.AccessKey == "AK" && len(tg.Secret) == 1, "target: %+v %v", tg, err)
		require(t, s.Close() == nil, "close")
	}
}

// The bucket settings of a deleted project stay as long as it has a backup.
func TestDeleteProjectKeepsTarget(t *testing.T) {
	for _, backups := range []int{0, 1} {
		s, _ := open(t)
		p, err := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
		require(t, err == nil, "project: %v", err)
		_, err = s.db.Exec(`INSERT INTO backup_targets VALUES (?, 'https://b', 'r', 'b', 'p', 'AK', x'03')`, p.ID)
		require(t, err == nil, "target: %v", err)
		for range backups {
			_, err = s.db.Exec(`INSERT INTO backups (id, project_id, database_id, database_name, engine, version, kind, status, local, started_at) VALUES ('bk_a', ?, 'db_a', 'main', 'redis', '8', 'final', 'done', 1, 1)`, p.ID)
			require(t, err == nil, "backup: %v", err)
		}
		require(t, s.DeleteProject(p.ID) != nil, "deleted without StartRemoving")
		_, err = s.db.Exec(`UPDATE projects SET deleting = 1`)
		require(t, err == nil && s.StartRemoving(p.ID) == nil, "start: %v", err)
		_, err = s.CreateDeploy(Deploy{ProjectID: p.ID, Ref: "main"})
		require(t, err != nil && strings.Contains(err.Error(), ErrProjectDeleting.Error()), "a deploy began: %v", err)
		require(t, s.DeleteProject(p.ID) == nil, "delete")
		_, err = s.GetBackupTarget(p.ID)
		require(t, (err == nil) == (backups > 0), "%d backups, target: %v", backups, err)
	}
}
