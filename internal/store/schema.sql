CREATE TABLE IF NOT EXISTS teams (
  id         TEXT PRIMARY KEY,
  name       TEXT NOT NULL,
  created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS projects (
  id         TEXT PRIMARY KEY,
  team_id    TEXT NOT NULL REFERENCES teams(id),
  name       TEXT NOT NULL UNIQUE,
  repo_url   TEXT NOT NULL,
  branch     TEXT NOT NULL,
  port       INTEGER NOT NULL,
  private_egress INTEGER NOT NULL DEFAULT 0, -- runtime opt-in to private ranges; migrate adds it to older databases
  github_repo_id INTEGER NOT NULL DEFAULT 0,  -- the linked repo's immutable id; 0 is unlinked
  github_repo    TEXT NOT NULL DEFAULT '',    -- owner/name, refreshed from events
  installation_id INTEGER NOT NULL DEFAULT 0,
  fork_preview_env INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS projects_team ON projects(team_id);
-- projects_github_repo (one project per repo) is created by migrate, after
-- the github columns exist on older databases.

-- The box's one GitHub App. pem, webhook_secret and client_secret are sealed.
CREATE TABLE IF NOT EXISTS github_app (
  id             INTEGER PRIMARY KEY CHECK (id = 1),
  app_id         INTEGER NOT NULL,
  slug           TEXT NOT NULL,
  client_id      TEXT NOT NULL,
  pem            BLOB NOT NULL,
  webhook_secret BLOB NOT NULL,
  client_secret  BLOB NOT NULL,
  created_at     INTEGER NOT NULL
);

-- An installation belongs to the team that linked a repo from it first.
CREATE TABLE IF NOT EXISTS github_installations (
  id        INTEGER PRIMARY KEY,
  team_id   TEXT NOT NULL REFERENCES teams(id),
  account   TEXT NOT NULL,
  suspended INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS deploys (
  id           TEXT PRIMARY KEY,
  project_id   TEXT NOT NULL REFERENCES projects(id),
  ref          TEXT NOT NULL,
  commit_sha   TEXT NOT NULL DEFAULT '',
  image        TEXT NOT NULL DEFAULT '',
  container_id TEXT NOT NULL DEFAULT '',
  addr         TEXT NOT NULL DEFAULT '',
  status       TEXT NOT NULL CHECK (status IN ('building', 'starting', 'live', 'failed', 'superseded')),
  error        TEXT NOT NULL DEFAULT '',
  env          TEXT NOT NULL DEFAULT '{}', -- JSON of key to sealed value; never plaintext
  created_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS deploys_project ON deploys(project_id, created_at);
CREATE INDEX IF NOT EXISTS deploys_status ON deploys(status);

CREATE TABLE IF NOT EXISTS env (
  project_id TEXT NOT NULL REFERENCES projects(id),
  key        TEXT NOT NULL,
  sealed     BLOB NOT NULL,
  PRIMARY KEY (project_id, key)
);

CREATE TABLE IF NOT EXISTS tokens (
  id         TEXT PRIMARY KEY,
  team_id    TEXT NOT NULL REFERENCES teams(id),
  project_id TEXT NOT NULL DEFAULT '',
  actions    TEXT NOT NULL,
  hash       TEXT NOT NULL UNIQUE,
  expires_at INTEGER NOT NULL,
  revoked_at INTEGER
);

CREATE TABLE IF NOT EXISTS audit (
  id      INTEGER PRIMARY KEY AUTOINCREMENT,
  team_id TEXT NOT NULL,
  actor   TEXT NOT NULL,
  action  TEXT NOT NULL,
  target  TEXT NOT NULL,
  ip      TEXT NOT NULL,
  at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS audit_team ON audit(team_id, id);

CREATE TRIGGER IF NOT EXISTS audit_no_update BEFORE UPDATE ON audit
BEGIN SELECT RAISE(ABORT, 'audit log is append-only'); END;
CREATE TRIGGER IF NOT EXISTS audit_no_delete BEFORE DELETE ON audit
BEGIN SELECT RAISE(ABORT, 'audit log is append-only'); END;

-- Webhook delivery ids already accepted (X-GitHub-Delivery), pruned after 30 days.
CREATE TABLE IF NOT EXISTS github_deliveries (
  id          TEXT PRIMARY KEY,
  received_at INTEGER NOT NULL
);
