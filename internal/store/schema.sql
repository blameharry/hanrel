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
  private_egress INTEGER NOT NULL DEFAULT 0, -- runtime opt-in to private ranges; migrate adds it to older databases
  github_repo_id INTEGER NOT NULL DEFAULT 0,  -- the linked repo's immutable id; 0 is unlinked
  github_repo    TEXT NOT NULL DEFAULT '',    -- owner/name, refreshed from events
  installation_id INTEGER NOT NULL DEFAULT 0,
  fork_preview_env INTEGER NOT NULL DEFAULT 0,
  deleting     INTEGER NOT NULL DEFAULT 0, -- 1: its databases are backed up first, 2: being removed; see deletion.go
  delete_error TEXT NOT NULL DEFAULT '',   -- why the last deletion stopped
  skip_final   INTEGER NOT NULL DEFAULT 0, -- deleting: take no final backups
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS projects_team ON projects(team_id);
-- projects_github_repo (one project per repo) is created by migrate, after
-- the github columns exist on older databases.

-- What a project runs. Exactly one service per project is primary: its host
-- is the project's name. migrate makes it for projects of older databases.
CREATE TABLE IF NOT EXISTS services (
  id         TEXT PRIMARY KEY,
  project_id TEXT NOT NULL REFERENCES projects(id),
  name       TEXT NOT NULL,             -- DNS label, the name on the project network
  type       TEXT NOT NULL CHECK (type IN ('web', 'private', 'worker', 'cron', 'static')),
  host       TEXT NOT NULL DEFAULT '',  -- first label of the public host; '' is not public
  is_primary INTEGER NOT NULL DEFAULT 0,
  config     TEXT NOT NULL DEFAULT '{}', -- JSON, store.ServiceConfig
  managed_by TEXT NOT NULL DEFAULT '',   -- 'blueprint' (declared in the production branch's hanrel.yaml) makes it read only in the API
  left_commit TEXT NOT NULL DEFAULT '',  -- the commit whose hanrel.yaml no longer declares it; that commit never redeploys it
  deleting   INTEGER NOT NULL DEFAULT 0, -- being deleted: hidden, but still holding its name and host
  created_at INTEGER NOT NULL,
  UNIQUE (project_id, name)
);
CREATE UNIQUE INDEX IF NOT EXISTS services_host ON services(host) WHERE host != '';
CREATE UNIQUE INDEX IF NOT EXISTS services_primary ON services(project_id) WHERE is_primary = 1;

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

-- Box settings, each sealed (the DNS provider token, for one).
CREATE TABLE IF NOT EXISTS settings (
  key    TEXT PRIMARY KEY,
  sealed BLOB NOT NULL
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
  created_at   INTEGER NOT NULL,
  preview_id   TEXT NOT NULL DEFAULT '', -- '' is production; migrate adds it to older databases
  service_id   TEXT NOT NULL DEFAULT '', -- kept after its service is deleted
  config       TEXT NOT NULL DEFAULT '{}', -- the service's config when the deploy was made
  built_at     INTEGER NOT NULL DEFAULT 0, -- when the build ended; 0: not built (yet, or a rollback)
  finished_at  INTEGER NOT NULL DEFAULT 0, -- when it first went live or failed
  plain_env    TEXT NOT NULL DEFAULT '[]', -- JSON list of the env keys whose value is hanrel.yaml's, so not a secret
  restarts       INTEGER NOT NULL DEFAULT 0, -- how often it ended by itself while live, and Docker started it again
  restarts_oom   INTEGER NOT NULL DEFAULT 0, -- how many of them were for memory
  restarts_killed INTEGER NOT NULL DEFAULT 0, -- how many more were killed, probably for memory
  restarted_at   INTEGER NOT NULL DEFAULT 0, -- the last time
  restart_reason TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS deploys_project ON deploys(project_id, created_at);
CREATE INDEX IF NOT EXISTS deploys_status ON deploys(status);

-- The history of cron services, the newest runs of each (deploy.keepRuns).
CREATE TABLE IF NOT EXISTS cron_runs (
  id           TEXT PRIMARY KEY,
  project_id   TEXT NOT NULL REFERENCES projects(id),
  service_id   TEXT NOT NULL,
  deploy_id    TEXT NOT NULL,
  preview_id   TEXT NOT NULL DEFAULT '', -- '' is production
  trigger_kind TEXT NOT NULL CHECK (trigger_kind IN ('schedule', 'manual')),
  status       TEXT NOT NULL CHECK (status IN ('running', 'succeeded', 'failed')),
  exit_code    INTEGER,
  error        TEXT NOT NULL DEFAULT '',
  started_at   INTEGER NOT NULL,
  finished_at  INTEGER
);
CREATE INDEX IF NOT EXISTS cron_runs_service ON cron_runs(service_id, started_at);

-- Older databases (keyed by project, or without environments) are rebuilt by
-- migrate: their keys move to the project's primary service.
CREATE TABLE IF NOT EXISTS env (
  service_id  TEXT NOT NULL REFERENCES services(id),
  environment TEXT NOT NULL DEFAULT 'production' CHECK (environment IN ('production', 'preview')),
  key         TEXT NOT NULL,
  sealed      BLOB NOT NULL,
  generated   INTEGER NOT NULL DEFAULT 0, -- hanrel made the value up (generate: true) and nobody replaced it
  PRIMARY KEY (service_id, environment, key)
);

-- Services only a branch's hanrel.yaml declares, each in that branch's preview
-- alone. They are never read for production: no name, type, host, env or
-- limit of theirs can get in its way. IDs share the form of services' IDs.
CREATE TABLE IF NOT EXISTS preview_services (
  id         TEXT PRIMARY KEY,
  project_id TEXT NOT NULL REFERENCES projects(id),
  preview_id TEXT NOT NULL,
  name       TEXT NOT NULL,
  type       TEXT NOT NULL CHECK (type IN ('web', 'private', 'worker', 'cron', 'static')),
  is_primary INTEGER NOT NULL DEFAULT 0, -- serves the preview's own host
  created_at INTEGER NOT NULL,
  UNIQUE (preview_id, name)
);

-- The values the production branch's hanrel.yaml sets. They never touch env: a
-- key someone set there is refused in the file, and a generated value is only
-- covered while the file sets the key.
CREATE TABLE IF NOT EXISTS blueprint_env (
  service_id  TEXT NOT NULL REFERENCES services(id),
  environment TEXT NOT NULL CHECK (environment IN ('production', 'preview')),
  key         TEXT NOT NULL,
  sealed      BLOB NOT NULL,
  PRIMARY KEY (service_id, environment, key)
);

-- Managed Postgres and Redis servers. name is the host name on the project
-- network, so it is unique among the project's services too (nameTaken).
CREATE TABLE IF NOT EXISTS databases (
  id         TEXT PRIMARY KEY,
  project_id TEXT NOT NULL REFERENCES projects(id),
  name       TEXT NOT NULL,
  engine     TEXT NOT NULL CHECK (engine IN ('postgres', 'redis')),
  version    TEXT NOT NULL,              -- major version, fixed at creation
  config     TEXT NOT NULL DEFAULT '{}', -- JSON, store.DatabaseConfig
  password   BLOB NOT NULL,              -- sealed
  volume     TEXT NOT NULL,              -- the Docker volume that holds the data now
  initialized INTEGER NOT NULL DEFAULT 0, -- it has answered once: from then on a missing volume is lost data
  status     TEXT NOT NULL CHECK (status IN ('creating', 'available', 'restoring', 'failed', 'deleting')),
  error      TEXT NOT NULL DEFAULT '',
  managed_by TEXT NOT NULL DEFAULT '',   -- 'blueprint' makes it read only in the API
  created_at INTEGER NOT NULL,
  skip_final   INTEGER NOT NULL DEFAULT 0, -- deleting: take no final backup
  restarts       INTEGER NOT NULL DEFAULT 0, -- how often it ended by itself, and Docker started it again
  restarted_at   INTEGER NOT NULL DEFAULT 0, -- the last time
  restart_reason TEXT NOT NULL DEFAULT '',
  UNIQUE (project_id, name)
);

-- Dumps, on this box (local) and in the project's bucket (remote, a URL).
-- No foreign keys: a backup outlives its database, and its project.
CREATE TABLE IF NOT EXISTS backups (
  id            TEXT PRIMARY KEY,
  project_id    TEXT NOT NULL,
  database_id   TEXT NOT NULL,
  database_name TEXT NOT NULL,
  engine        TEXT NOT NULL,
  version       TEXT NOT NULL,
  kind          TEXT NOT NULL CHECK (kind IN ('scheduled', 'manual', 'final', 'restore')),
  status        TEXT NOT NULL CHECK (status IN ('running', 'done', 'failed')),
  error         TEXT NOT NULL DEFAULT '',
  size          INTEGER NOT NULL DEFAULT 0,
  sha256        TEXT NOT NULL DEFAULT '',
  local         INTEGER NOT NULL DEFAULT 0,
  remote        TEXT NOT NULL DEFAULT '',
  settings      BLOB,                      -- sealed ALTER DATABASE settings; NULL is none
  started_at    INTEGER NOT NULL,
  finished_at   INTEGER,
  team_id       TEXT NOT NULL DEFAULT '', -- set once its project is deleted, with the name that had
  project_name  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS backups_project ON backups(project_id, database_id, started_at);

-- The Postgres a project's previews share, one per major version in use. Never
-- production's; removed with the last database on it.
CREATE TABLE IF NOT EXISTS preview_servers (
  id         TEXT PRIMARY KEY,
  project_id TEXT NOT NULL REFERENCES projects(id),
  version    TEXT NOT NULL,
  password   BLOB NOT NULL, -- sealed
  ready      INTEGER NOT NULL DEFAULT 0,
  error      TEXT NOT NULL DEFAULT '', -- why hanrel stopped it: the disk
  created_at INTEGER NOT NULL,
  UNIQUE (project_id, version)
);

-- What a preview has for each database name: a database and role on the preview
-- server, or a Redis of its own (server_id ''). Kept until it is removed, so a
-- teardown that failed can be finished.
CREATE TABLE IF NOT EXISTS preview_databases (
  id         TEXT PRIMARY KEY,
  preview_id TEXT NOT NULL REFERENCES previews(id),
  name       TEXT NOT NULL,
  engine     TEXT NOT NULL CHECK (engine IN ('postgres', 'redis')),
  version    TEXT NOT NULL,
  server_id  TEXT NOT NULL,
  password   BLOB NOT NULL, -- sealed
  network    TEXT NOT NULL, -- the preview's
  copy_from  TEXT NOT NULL, -- the production database it stands for, or ''; its previewCopy decides at each fill
  ready      INTEGER NOT NULL DEFAULT 0,
  replaced   INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS preview_databases_name ON preview_databases(preview_id, name) WHERE replaced = 0;
CREATE INDEX IF NOT EXISTS preview_databases_server ON preview_databases(server_id);

-- The services whose previewSeed ran in a preview since its databases were made.
CREATE TABLE IF NOT EXISTS preview_seeds (
  preview_id TEXT NOT NULL REFERENCES previews(id),
  service_id TEXT NOT NULL,
  PRIMARY KEY (preview_id, service_id)
);

-- Requests to put a backup into a database, each consumed once.
CREATE TABLE IF NOT EXISTS restores (
  id          TEXT PRIMARY KEY,
  project_id  TEXT NOT NULL REFERENCES projects(id),
  database_id TEXT NOT NULL,
  backup_id   TEXT NOT NULL,
  status      TEXT NOT NULL CHECK (status IN ('pending', 'running', 'switched', 'done', 'failed')),
  error       TEXT NOT NULL DEFAULT '',
  fresh       INTEGER NOT NULL DEFAULT 0,  -- into the database created for it
  tries       INTEGER NOT NULL DEFAULT 0,
  old_volume  TEXT NOT NULL DEFAULT '',    -- where the data was before the switch
  created_at  INTEGER NOT NULL,
  finished_at INTEGER
);
CREATE INDEX IF NOT EXISTS restores_database ON restores(database_id, created_at);

-- The bucket a project's backups are copied to. secret is sealed. It outlives
-- its project as long as that has backups.
CREATE TABLE IF NOT EXISTS backup_targets (
  project_id TEXT PRIMARY KEY,
  endpoint   TEXT NOT NULL,
  region     TEXT NOT NULL,
  bucket     TEXT NOT NULL,
  prefix     TEXT NOT NULL,
  access_key TEXT NOT NULL,
  secret     BLOB NOT NULL
);

-- Env var key of a service is property of a database, resolved at each deploy.
CREATE TABLE IF NOT EXISTS database_links (
  service_id  TEXT NOT NULL REFERENCES services(id),
  key         TEXT NOT NULL,
  database_id TEXT NOT NULL REFERENCES databases(id),
  property    TEXT NOT NULL,
  managed     INTEGER NOT NULL DEFAULT 0, -- 0: the API's, 1: hanrel.yaml's, 2: the API's, and hanrel.yaml declares it too
  PRIMARY KEY (service_id, key)
);
CREATE INDEX IF NOT EXISTS database_links_database ON database_links(database_id);

-- Env var key of a service is property of the address of service target_id, of
-- the same project, resolved at each deploy.
CREATE TABLE IF NOT EXISTS service_links (
  service_id TEXT NOT NULL REFERENCES services(id),
  key        TEXT NOT NULL,
  target_id  TEXT NOT NULL REFERENCES services(id),
  property   TEXT NOT NULL,
  managed    INTEGER NOT NULL DEFAULT 0, -- as in database_links
  PRIMARY KEY (service_id, key)
);
CREATE INDEX IF NOT EXISTS service_links_target ON service_links(target_id);

-- One preview per branch, or per pull request (fork = 1 for fork PRs).
CREATE TABLE IF NOT EXISTS previews (
  id           TEXT PRIMARY KEY,
  project_id   TEXT NOT NULL REFERENCES projects(id),
  branch       TEXT NOT NULL,
  pr           INTEGER NOT NULL DEFAULT 0,
  fork         INTEGER NOT NULL DEFAULT 0,
  label        TEXT NOT NULL,
  head_sha     TEXT NOT NULL DEFAULT '',
  approved_sha TEXT NOT NULL DEFAULT '',
  approved_by  TEXT NOT NULL DEFAULT '',
  check_run_id INTEGER NOT NULL DEFAULT 0,
  comment_id   INTEGER NOT NULL DEFAULT 0,
  state        TEXT NOT NULL CHECK (state IN ('active', 'stopped', 'closed')),
  last_push_at INTEGER NOT NULL,
  created_at   INTEGER NOT NULL,
  UNIQUE (project_id, branch, pr, fork)
);

-- The one comment hanrel keeps on each pull request a preview serves (a
-- branch can head several PRs). open is cleared when the PR closes; a reopen
-- edits the same comment again.
CREATE TABLE IF NOT EXISTS preview_prs (
  preview_id TEXT NOT NULL REFERENCES previews(id),
  pr         INTEGER NOT NULL,
  comment_id INTEGER NOT NULL DEFAULT 0,
  open       INTEGER NOT NULL DEFAULT 1,
  PRIMARY KEY (preview_id, pr)
);

-- Every preview host ever handed out, by its first label (all live under the
-- preview domain). A row is never updated or reassigned: a branch host
-- belongs to its preview (deploy_id ''), a per-push host to its deploy.
CREATE TABLE IF NOT EXISTS routes (
  host       TEXT PRIMARY KEY,
  project_id TEXT NOT NULL,
  preview_id TEXT NOT NULL DEFAULT '',
  deploy_id  TEXT NOT NULL DEFAULT ''
);

-- actions is a JSON list; ["*"] is an admin token, every action of the
-- running release. user_id is the user who made it (directly or through
-- another token): the token never outlives or exceeds that user's membership.
CREATE TABLE IF NOT EXISTS tokens (
  id         TEXT PRIMARY KEY,
  team_id    TEXT NOT NULL REFERENCES teams(id),
  project_id TEXT NOT NULL DEFAULT '',
  actions    TEXT NOT NULL,
  hash       TEXT NOT NULL UNIQUE,
  expires_at INTEGER NOT NULL,
  revoked_at INTEGER,
  user_id    TEXT NOT NULL DEFAULT '', -- '' is no user (bootstrap); migrate adds it to older databases
  name       TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL DEFAULT 0 -- 0 is unknown (made by an older release)
);

-- password_hash is argon2id with its parameters. totp_secret is sealed, NULL
-- when TOTP is off; totp_step is the last 30 s step a code was accepted for,
-- so no code works twice. github_id is the linked account's immutable id (0:
-- none), unique by an index migrate creates.
CREATE TABLE IF NOT EXISTS users (
  id            TEXT PRIMARY KEY,
  email         TEXT NOT NULL UNIQUE, -- lower case
  name          TEXT NOT NULL,
  password_hash TEXT NOT NULL,
  created_at    INTEGER NOT NULL,
  totp_secret   BLOB,
  totp_step     INTEGER NOT NULL DEFAULT 0,
  github_id     INTEGER NOT NULL DEFAULT 0,
  github_login  TEXT NOT NULL DEFAULT ''
);

-- WebAuthn credentials: credential is the library's JSON record (public key,
-- sign counter), credential_id its id in hex.
CREATE TABLE IF NOT EXISTS passkeys (
  id            TEXT PRIMARY KEY,
  user_id       TEXT NOT NULL REFERENCES users(id),
  credential_id TEXT NOT NULL UNIQUE,
  name          TEXT NOT NULL,
  credential    TEXT NOT NULL,
  created_at    INTEGER NOT NULL,
  used_at       INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS passkeys_user ON passkeys(user_id);

CREATE TABLE IF NOT EXISTS memberships (
  user_id    TEXT NOT NULL REFERENCES users(id),
  team_id    TEXT NOT NULL REFERENCES teams(id),
  role       TEXT NOT NULL CHECK (role IN ('owner', 'member')),
  created_at INTEGER NOT NULL,
  PRIMARY KEY (user_id, team_id)
);
CREATE INDEX IF NOT EXISTS memberships_team ON memberships(team_id);

-- Pending invites, by the hash of the token in the link. A row is deleted
-- when it is accepted or revoked; the audit log keeps the history.
CREATE TABLE IF NOT EXISTS invites (
  id         TEXT PRIMARY KEY,
  hash       TEXT NOT NULL UNIQUE,
  team_id    TEXT NOT NULL REFERENCES teams(id),
  email      TEXT NOT NULL,
  role       TEXT NOT NULL CHECK (role IN ('owner', 'member')),
  created_by TEXT NOT NULL REFERENCES users(id),
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  UNIQUE (team_id, email)
);

-- Pending account resets, one per user, by the hash of the token in the link.
CREATE TABLE IF NOT EXISTS resets (
  user_id    TEXT PRIMARY KEY REFERENCES users(id),
  hash       TEXT NOT NULL UNIQUE,
  expires_at INTEGER NOT NULL
);

-- Browser sessions, by the SHA-256 of the cookie value. reauth_at is the last
-- explicit re-auth (0: none; a login does not count).
CREATE TABLE IF NOT EXISTS sessions (
  hash       TEXT PRIMARY KEY,
  user_id    TEXT NOT NULL REFERENCES users(id),
  created_at INTEGER NOT NULL,
  seen_at    INTEGER NOT NULL,
  reauth_at  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS sessions_user ON sessions(user_id);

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

-- The last GitHub listing of a linked repo, for polling and reconcile:
-- branches is JSON of name to head SHA, pulls of PR number to head SHA, head
-- ref and fork flag. The ETags are the space separated per page ETags.
CREATE TABLE IF NOT EXISTS github_poll (
  repo_id       INTEGER PRIMARY KEY,
  branches_etag TEXT NOT NULL DEFAULT '',
  pulls_etag    TEXT NOT NULL DEFAULT '',
  branches      TEXT NOT NULL DEFAULT '{}',
  pulls         TEXT NOT NULL DEFAULT '{}'
);

-- Custom domains. A project may claim any host; the claim is worth nothing
-- until verified (verified_at set), and a host has one verified row at most
-- (domains_verified), across every team. token is the public value the
-- owner puts in a TXT record, not a secret.
CREATE TABLE IF NOT EXISTS domains (
  project_id  TEXT NOT NULL REFERENCES projects(id),
  host        TEXT NOT NULL,
  challenge   TEXT NOT NULL CHECK (challenge IN ('http-01', 'dns-01')),
  token       TEXT NOT NULL,
  verified_at INTEGER NOT NULL DEFAULT 0,
  reaches     INTEGER NOT NULL DEFAULT 0, -- DNS last said that the host points at this box
  created_at  INTEGER NOT NULL,
  PRIMARY KEY (project_id, host)
);
CREATE UNIQUE INDEX IF NOT EXISTS domains_verified ON domains(host) WHERE verified_at != 0;

-- Where a team's alerts go (internal/alerts). url is sealed, and never leaves
-- the server but to its own host. kinds is JSON of each kind that is on to when
-- it was switched on, and previews when previews were (0: they are off): what
-- was open before is no news.
CREATE TABLE IF NOT EXISTS webhooks (
  id         TEXT PRIMARY KEY,
  team_id    TEXT NOT NULL REFERENCES teams(id),
  name       TEXT NOT NULL,
  format     TEXT NOT NULL CHECK (format IN ('discord', 'slack', 'json')),
  host       TEXT NOT NULL,
  url        BLOB NOT NULL,
  kinds      TEXT NOT NULL,
  previews   INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  sent_at    INTEGER NOT NULL DEFAULT 0, -- the last message it took
  failed_at  INTEGER NOT NULL DEFAULT 0, -- the last one it did not; 0 once it takes one again
  error      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS webhooks_team ON webhooks(team_id);

-- What is wrong now, and for a day what was. key names the thing, such as
-- 'app s_1/'. since also tells one time that it was wrong from the next.
CREATE TABLE IF NOT EXISTS alerts (
  key        TEXT PRIMARY KEY,
  team_id    TEXT NOT NULL,
  project_id TEXT NOT NULL, -- '' is the server's own
  kind       TEXT NOT NULL,
  preview    INTEGER NOT NULL,
  title      TEXT NOT NULL,
  subject    TEXT NOT NULL,
  reason     TEXT NOT NULL,
  path       TEXT NOT NULL, -- of its page in the dashboard
  since      INTEGER NOT NULL,
  last_at    INTEGER NOT NULL, -- when it last happened again
  count      INTEGER NOT NULL,
  gone_at    INTEGER NOT NULL DEFAULT 0, -- first seen fine, but not for long enough yet
  closed_at  INTEGER NOT NULL DEFAULT 0, -- fine again
  returns    INTEGER NOT NULL DEFAULT 0  -- how often it was wrong again soon after
);

-- What each webhook was last told of an alert.
CREATE TABLE IF NOT EXISTS alerts_sent (
  webhook_id TEXT NOT NULL REFERENCES webhooks(id) ON DELETE CASCADE,
  key        TEXT NOT NULL REFERENCES alerts(key) ON DELETE CASCADE,
  since      INTEGER NOT NULL,
  at         INTEGER NOT NULL,
  closed     INTEGER NOT NULL DEFAULT 0, -- it was told that it is fine again
  old        INTEGER NOT NULL DEFAULT 0, -- it was told nothing: this was open before
  PRIMARY KEY (webhook_id, key)
);
