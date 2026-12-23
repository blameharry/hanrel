package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

// Racing setups create exactly one owner.
func TestCreateOwnerOnce(t *testing.T) {
	s, _ := open(t)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() { _, errs[i] = s.CreateOwner(strconv.Itoa(i)+"@example.test", "n", "h") })
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
		} else {
			require(t, errors.Is(err, ErrExists), "loser: %v", err)
		}
	}
	require(t, won == 1, "%d owners", won)
}

// A database from before users gains the tables, and only its bootstrap
// tokens become admin tokens.
func TestTokenMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hanrel.db")
	old, err := sql.Open("sqlite", "file:"+path)
	require(t, err == nil, "open raw: %v", err)
	const all = `["projects:create","projects:read","deploys:create","deploys:read","deploys:rollback","env:write","logs:read","tokens:create","audit:read"]`
	exp := time.Now().Add(time.Hour).UnixNano()
	_, err = old.Exec(`CREATE TABLE teams (id TEXT PRIMARY KEY, name TEXT NOT NULL, created_at INTEGER NOT NULL);
CREATE TABLE tokens (id TEXT PRIMARY KEY, team_id TEXT NOT NULL REFERENCES teams(id), project_id TEXT NOT NULL DEFAULT '',
  actions TEXT NOT NULL, hash TEXT NOT NULL UNIQUE, expires_at INTEGER NOT NULL, revoked_at INTEGER);
CREATE TABLE audit (id INTEGER PRIMARY KEY AUTOINCREMENT, team_id TEXT NOT NULL, actor TEXT NOT NULL, action TEXT NOT NULL,
  target TEXT NOT NULL, ip TEXT NOT NULL, at INTEGER NOT NULL);
INSERT INTO teams VALUES ('default', 'default', 1), ('tm_b', 'b', 1);
INSERT INTO audit (team_id, actor, action, target, ip, at) VALUES ('default', 't_boot', 'tokens:create', 't_minted', '', 1);`)
	require(t, err == nil, "old schema: %v", err)
	for _, tok := range [][4]string{
		{"t_boot", "default", "", all},
		{"t_minted", "default", "", all}, // audited: somebody asked for exactly these actions
		{"t_scoped", "default", "p_x", all},
		{"t_other", "tm_b", "", all},
		{"t_narrow", "default", "", `["projects:read"]`},
	} {
		_, err = old.Exec(`INSERT INTO tokens VALUES (?, ?, ?, ?, ?, ?, NULL)`, tok[0], tok[1], tok[2], tok[3], hashToken(tok[0]), exp)
		require(t, err == nil, "insert: %v", err)
	}
	require(t, old.Close() == nil, "close raw")

	for range 2 { // the second open finds the database migrated already
		s, err := Open(path)
		require(t, err == nil, "open: %v", err)
		for _, id := range []string{"t_boot", "t_minted", "t_scoped", "t_other", "t_narrow"} {
			tok, err := s.AuthToken(id)
			require(t, err == nil && tok.UserID == "", "%s: %+v %v", id, tok, err)
			require(t, slices.Equal(tok.Actions, []string{AdminAction}) == (id == "t_boot"), "%s actions: %v", id, tok.Actions)
		}
		list, err := s.ListTokens(DefaultTeam, "", "")
		require(t, err == nil && len(list) == 4 && list[0].Name == "" && list[0].CreatedAt == nil, "list: %+v %v", list, err)
		has, err := s.HasUsers()
		require(t, err == nil && !has, "users: %v %v", has, err)
		require(t, s.Close() == nil, "close")
	}
}

// Two users cannot share a GitHub account, and a reset clears every factor.
func TestFactorsStore(t *testing.T) {
	s, _ := open(t)
	u, err := s.CreateOwner("a@example.test", "A", "h")
	require(t, err == nil, "owner: %v", err)
	as := func(u User) Actor { // signed in, with whatever password hash the user has now
		plain, err := s.CreateSession(u.ID, u.PasswordHash, "")
		require(t, err == nil, "session: %v", err)
		return Actor{Session: plain, UserID: u.ID}
	}
	ua := as(u)
	owner := ua
	owner.TeamID, owner.Role = DefaultTeam, RoleOwner
	token, _, err := s.CreateInvite(owner, "b@example.test", RoleMember)
	require(t, err == nil, "invite: %v", err)
	b, _, err := s.AcceptInvite(token, "", "B", "h", "")
	require(t, err == nil, "accept: %v", err)
	ba := as(b)

	require(t, s.SetGitHub(ua, 7, "a") == nil, "link")
	require(t, errors.Is(s.SetGitHub(ba, 7, "a"), ErrExists), "one GitHub account, two users")
	require(t, s.SetGitHub(ba, 0, "") == nil && s.SetGitHub(ua, 7, "a2") == nil, "unlinked users do not collide")
	_, err = s.UserByGitHub(0)
	require(t, errors.Is(err, ErrNotFound), "github id 0 matched a user: %v", err)

	has, err := s.HasSealedData()
	require(t, err == nil && !has, "sealed: %v %v", has, err)
	require(t, s.SetTOTP(ua, []byte{1}, 10) == nil, "totp")
	has, err = s.HasSealedData()
	require(t, err == nil && has, "a TOTP secret is sealed data: %v %v", has, err)
	for step, want := range map[int64]bool{10: false, 9: false} {
		ok, err := s.UseTOTPStep(u.ID, step)
		require(t, err == nil && ok == want, "step %d: %v %v", step, ok, err)
	}
	ok, err := s.UseTOTPStep(u.ID, 11)
	require(t, err == nil && ok, "next step: %v %v", ok, err)

	require(t, s.AddPasskey(ua, "k", []byte{1}, []byte("{}")) == nil, "passkey")
	require(t, errors.Is(s.AddPasskey(ba, "k", []byte{1}, []byte("{}")), ErrExists), "one credential, two users")
	ps, err := s.Passkeys(u.ID)
	require(t, err == nil && len(ps) == 1, "passkeys: %v %v", ps, err)
	require(t, errors.Is(s.DeletePasskey(ba, ps[0].ID), ErrNotFound), "deleted someone else's passkey")

	reset, _, err := s.CreateReset(owner, u.ID)
	require(t, err == nil && s.UseReset(reset, "h2") == nil, "reset: %v", err)
	u, err = s.UserByID(u.ID)
	require(t, err == nil && !u.TOTP && u.GitHubLogin == "" && u.PasswordHash == "h2", "after reset: %+v %v", u, err)
	ps, err = s.Passkeys(u.ID)
	require(t, err == nil && len(ps) == 0, "passkeys after reset: %v %v", ps, err)
	for name, err := range map[string]error{ // the reset ended the session
		"github": s.SetGitHub(ua, 9, "x"), "totp": s.SetTOTP(ua, []byte{1}, 1),
		"passkey": s.AddPasskey(ua, "k", []byte{9}, []byte("{}")), "remove": s.DeletePasskey(ua, "pk_x"),
	} {
		require(t, errors.Is(err, ErrActor), "%s after sign out: %v", name, err)
	}
}

// The write checks its actor in its own transaction.
func TestActor(t *testing.T) {
	s, _ := open(t)
	u, err := s.CreateOwner("a@example.test", "A", "h")
	require(t, err == nil, "owner: %v", err)
	sess, err := s.CreateSession(u.ID, "h", "")
	require(t, err == nil, "session: %v", err)
	_, tok, err := s.CreateToken(Token{TeamID: DefaultTeam, Actions: []string{AdminAction}})
	require(t, err == nil, "token: %v", err)
	owner := Actor{Session: sess, UserID: u.ID, TeamID: DefaultTeam, Role: RoleOwner}
	admin := Actor{TokenID: tok.ID, TeamID: DefaultTeam, Role: RoleOwner}
	require(t, owner.check(s.db) == nil && admin.check(s.db) == nil, "valid actors refused")
	for name, a := range map[string]Actor{
		"nobody":          {},
		"no session":      {Session: "x", UserID: u.ID},
		"other user":      {Session: sess, UserID: "u_x"},
		"other team":      {Session: sess, UserID: u.ID, TeamID: "tm_x", Role: RoleMember},
		"user as a token": {TokenID: tok.ID, UserID: u.ID},
	} {
		require(t, errors.Is(a.check(s.db), ErrActor), "%s passed", name)
	}
	_, err = s.db.Exec(`UPDATE memberships SET role = 'member'`)
	require(t, err == nil, "demote: %v", err)
	require(t, errors.Is(owner.check(s.db), ErrActor), "a demoted owner passed")
	owner.Role = RoleMember
	require(t, owner.check(s.db) == nil, "a member refused")
	_, _, err = s.CreateTokenAs(owner, Token{TeamID: DefaultTeam, UserID: u.ID})
	require(t, err == nil, "token as a member: %v", err)
	require(t, s.RevokeToken(DefaultTeam, "", tok.ID) == nil && errors.Is(admin.check(s.db), ErrActor), "a revoked token passed")
	require(t, s.EndSession(sess) == nil, "end")
	require(t, errors.Is(s.SetPassword(owner, "h2"), ErrActor), "a signed out session set a password")
	_, _, err = s.CreateTokenAs(owner, Token{TeamID: DefaultTeam, UserID: u.ID})
	require(t, errors.Is(err, ErrActor), "a signed out session made a token: %v", err)
}

// Deploys from before the timing columns keep working, with no times.
func TestDeployTimesMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hanrel.db")
	old, err := sql.Open("sqlite", "file:"+path)
	require(t, err == nil, "open raw: %v", err)
	_, err = old.Exec(`CREATE TABLE teams (id TEXT PRIMARY KEY, name TEXT NOT NULL, created_at INTEGER NOT NULL);
CREATE TABLE projects (id TEXT PRIMARY KEY, team_id TEXT NOT NULL REFERENCES teams(id), name TEXT NOT NULL UNIQUE,
  repo_url TEXT NOT NULL, branch TEXT NOT NULL, port INTEGER NOT NULL, created_at INTEGER NOT NULL);
CREATE TABLE deploys (id TEXT PRIMARY KEY, project_id TEXT NOT NULL REFERENCES projects(id), ref TEXT NOT NULL,
  commit_sha TEXT NOT NULL DEFAULT '', image TEXT NOT NULL DEFAULT '', container_id TEXT NOT NULL DEFAULT '', addr TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL, error TEXT NOT NULL DEFAULT '', env TEXT NOT NULL DEFAULT '{}', created_at INTEGER NOT NULL);
INSERT INTO teams VALUES ('default', 'default', 1);
INSERT INTO projects VALUES ('p_old', 'default', 'old', 'https://github.com/a/b', 'main', 3000, 1);
INSERT INTO deploys (id, project_id, ref, status, created_at) VALUES ('d_old', 'p_old', 'main', 'live', 1);`)
	require(t, err == nil && old.Close() == nil, "old schema: %v", err)
	s, err := Open(path)
	require(t, err == nil, "open: %v", err)
	t.Cleanup(func() { _ = s.Close() })
	svc, err := s.PrimaryService("p_old")
	require(t, err == nil, "primary service: %v", err)
	d, err := s.LiveDeploy(svc.ID)
	require(t, err == nil && d.BuiltAt == nil && d.FinishedAt == nil, "old deploy: %+v %v", d, err)
	d.Status = "superseded"
	require(t, s.UpdateDeploy(d) == nil, "update")
	d, err = s.GetDeploy("d_old")
	require(t, err == nil && d.FinishedAt == nil, "an old deploy's end is unknown, not now: %+v %v", d, err)

	n, err := s.CreateDeploy(Deploy{ProjectID: "p_old", ServiceID: svc.ID, Ref: "main"})
	require(t, err == nil && n.BuiltAt == nil, "create: %v", err)
	n.Status = "starting"
	require(t, s.UpdateDeploy(n) == nil && s.PromoteDeploy(n.ID, "") == nil, "go live")
	n, err = s.GetDeploy(n.ID)
	latest, lerr := s.LatestDeploy(svc.ID)
	require(t, lerr == nil && latest.ID == n.ID, "latest: %+v %v", latest, lerr)
	require(t, err == nil && n.BuiltAt != nil && n.FinishedAt != nil && !n.FinishedAt.Before(*n.BuiltAt), "times: %+v %v", n, err)
}
