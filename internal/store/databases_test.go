package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/blameharry/hanrel/internal/validate"
)

func mkToken(t *testing.T, s *Store, team, project string) Actor {
	t.Helper()
	_, tok, err := s.CreateToken(Token{TeamID: team, ProjectID: project, Actions: []string{"databases:write"}})
	require(t, err == nil, "token: %v", err)
	return Actor{TokenID: tok.ID, TeamID: team, Role: RoleMember}
}

// A database made before databases existed (phase 4's schema) opens, keeps its
// rows and takes databases.
func TestDatabaseTablesMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hanrel.db")
	s, err := Open(path)
	require(t, err == nil, "open: %v", err)
	p, err := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	require(t, err == nil, "project: %v", err)
	require(t, s.Close() == nil, "close")
	raw, err := sql.Open("sqlite", "file:"+path)
	require(t, err == nil, "open raw: %v", err)
	_, err = raw.Exec(`DROP TABLE database_links; DROP TABLE databases;`)
	require(t, err == nil && raw.Close() == nil, "back to phase 4: %v", err)

	for range 2 {
		s, err = Open(path)
		require(t, err == nil, "reopen: %v", err)
		web, err := s.PrimaryService(p.ID)
		require(t, err == nil, "service kept: %v", err)
		dbs, err := s.ListDatabases(p.ID)
		require(t, err == nil && len(dbs) == 0, "databases: %v %v", dbs, err)
		d, err := s.CreateDatabase(mkToken(t, s, DefaultTeam, ""), Database{ProjectID: p.ID, Name: "main", Engine: Postgres, Version: "18", Password: []byte("x")}, []string{web.ID})
		require(t, err == nil, "create: %v", err)
		require(t, s.SetDatabaseStatus(d.ID, DBDeleting, "") == nil, "mark")
		_, err = s.db.Exec(`DELETE FROM database_links`)
		require(t, err == nil && s.DeleteDatabase(d.ID) == nil, "delete: %v", err)
		require(t, s.Close() == nil, "close")
	}
}

func TestDatabaseCRUD(t *testing.T) {
	s, _ := open(t)
	tok := mkToken(t, s, DefaultTeam, "")
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	q, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "blog", RepoURL: "https://github.com/a/c"})
	web, _ := s.PrimaryService(p.ID)
	otherWeb, _ := s.PrimaryService(q.ID)
	mk := func(project, name, engine string, services ...string) (Database, error) {
		return s.CreateDatabase(tok, Database{ProjectID: project, Name: name, Engine: engine, Version: "1", Password: []byte("sealed")}, services)
	}

	db, err := mk(p.ID, "main", Postgres, web.ID)
	require(t, err == nil && db.Status == DBCreating && db.Volume != "", "create: %+v %v", db, err)
	sealed, err := s.HasSealedData()
	require(t, err == nil && sealed, "a database's password needs the master key: %v", err)

	// One set of names for services and databases, in both directions.
	_, err = mk(p.ID, "main", Redis)
	require(t, errors.Is(err, ErrExists), "duplicate: %v", err)
	_, err = mk(p.ID, "web", Redis)
	require(t, errors.Is(err, ErrExists), "a service's name: %v", err)
	_, err = s.CreateService(Service{ProjectID: p.ID, Name: "main", Type: TypePrivate})
	require(t, errors.Is(err, ErrExists), "a service with a database's name: %v", err)
	_, err = mk(q.ID, "main", Postgres)
	require(t, err == nil, "the same name in another project: %v", err)
	_, err = mk(p.ID, "x", Postgres, otherWeb.ID)
	require(t, errors.Is(err, ErrNotFound), "linked another project's service: %v", err)
	_, err = s.GetDatabase(p.ID, "x")
	require(t, errors.Is(err, ErrNotFound), "a refused create left a row: %v", err)

	// The second Postgres does not take over DATABASE_URL.
	second, err := mk(p.ID, "second", Postgres, web.ID)
	require(t, err == nil, "second: %v", err)
	links, err := s.ServiceLinks(web.ID)
	require(t, err == nil && len(links) == 1 && links[0].Key == "DATABASE_URL" && links[0].Property == "url" && links[0].Database.ID == db.ID, "links: %+v %v", links, err)
	require(t, s.SetLink(tok, web, second, "DATABASE_URL", "url") == nil, "relink")
	links, _ = s.ServiceLinks(web.ID)
	require(t, len(links) == 1 && links[0].Database.ID == second.ID, "relinked: %+v", links)
	require(t, errors.Is(s.SetLink(tok, web, db, "K", "volume"), validate.ErrInvalid), "unknown property")
	require(t, errors.Is(s.SetLink(tok, web, db, "1K", "url"), validate.ErrInvalid), "bad key")
	require(t, errors.Is(s.SetLink(tok, otherWeb, db, "K", "url"), ErrNotFound), "linked across projects")
	require(t, errors.Is(s.DeleteLink(tok, web, "NOPE"), ErrNotFound), "missing link")

	require(t, errors.Is(setConfig(s, tok, db, DatabaseConfig{MemoryMB: 1}), validate.ErrInvalid), "tiny memory")
	require(t, setConfig(s, tok, db, DatabaseConfig{MemoryMB: 512}) == nil, "config")

	// Deleting is one way, and drops the links at once.
	require(t, errors.Is(s.DeleteDatabase(second.ID), ErrNotFound), "deleted without being marked")
	require(t, s.BeginDeleteDatabase(tok, second, false) == nil, "begin delete")
	links, _ = s.ServiceLinks(web.ID)
	require(t, len(links) == 0, "links to a deleted database: %+v", links)
	require(t, errors.Is(s.SetDatabaseStatus(second.ID, DBAvailable, ""), ErrDeleting), "brought back")
	require(t, errors.Is(s.SetLink(tok, web, second, "K", "url"), ErrNotFound), "linked a database that is going")
	require(t, errors.Is(setConfig(s, tok, second, DatabaseConfig{}), ErrNotFound), "configured a database that is going")
	require(t, s.DeleteDatabase(second.ID) == nil, "delete")

	// A service takes its links with it.
	side, _ := s.CreateService(Service{ProjectID: p.ID, Name: "side", Type: TypeWorker})
	require(t, s.SetLink(tok, side, db, "K", "host") == nil, "link side")
	require(t, s.MarkServiceDeleting(side.ID) == nil && s.DeleteService(side.ID) == nil, "delete a linked service")
}

func TestDatabaseCap(t *testing.T) {
	s, _ := open(t)
	tok := mkToken(t, s, DefaultTeam, "")
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	for i := range MaxDatabases + 1 {
		_, err := s.CreateDatabase(tok, Database{ProjectID: p.ID, Name: "db" + string(rune('a'+i)), Engine: Redis, Version: "8", Password: []byte("x")}, nil)
		require(t, (i < MaxDatabases && err == nil) || (i == MaxDatabases && errors.Is(err, ErrTooManyDatabases)), "database %d: %v", i+1, err)
	}
}

// Every write rechecks the token in its own transaction: one revoked, expired
// or limited elsewhere after the request was let in changes nothing.
func TestDatabaseWritesRecheckToken(t *testing.T) {
	s, _ := open(t)
	teamB, _ := s.CreateTeam("b")
	p, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	q, _ := s.CreateProject(Project{TeamID: DefaultTeam, Name: "blog", RepoURL: "https://github.com/a/c"})
	web, _ := s.PrimaryService(p.ID)
	good := mkToken(t, s, DefaultTeam, p.ID)
	db, err := s.CreateDatabase(good, Database{ProjectID: p.ID, Name: "main", Engine: Postgres, Version: "18", Password: []byte("x")}, nil)
	require(t, err == nil, "a project scoped token on its project: %v", err)
	require(t, s.SetLink(good, web, db, "K", "url") == nil, "link")

	revoked, expired := mkToken(t, s, DefaultTeam, ""), mkToken(t, s, DefaultTeam, "")
	require(t, s.RevokeToken(DefaultTeam, "", revoked.TokenID) == nil, "revoke")
	_, err = s.db.Exec(`UPDATE tokens SET expires_at = 1 WHERE id = ?`, expired.TokenID)
	require(t, err == nil, "expire: %v", err)
	for who, tok := range map[string]Actor{
		"revoked": revoked, "expired": expired, "unknown": {TokenID: "t_x", TeamID: DefaultTeam},
		"another team": mkToken(t, s, teamB, ""), "another project": mkToken(t, s, DefaultTeam, q.ID),
	} {
		_, err := s.CreateDatabase(tok, Database{ProjectID: p.ID, Name: "x", Engine: Redis, Version: "8", Password: []byte("x")}, nil)
		for what, err := range map[string]error{
			"create": err, "config": setConfig(s, tok, db, DatabaseConfig{PIDs: 200}), "delete": s.BeginDeleteDatabase(tok, db, false),
			"link": s.SetLink(tok, web, db, "K", "host"), "unlink": s.DeleteLink(tok, web, "K"),
		} {
			require(t, errors.Is(err, ErrNotFound) || errors.Is(err, ErrActor), "%s token, %s: %v", who, what, err)
		}
	}
	got, err := s.GetDatabase(p.ID, "main")
	require(t, err == nil && got.Status == DBCreating && got.Config.PIDs == 0, "changed by a refused write: %+v %v", got, err)
	links, _ := s.ServiceLinks(web.ID)
	require(t, len(links) == 1 && links[0].Property == "url", "links changed: %+v", links)
}

func setConfig(s *Store, by Actor, d Database, c DatabaseConfig) error {
	_, err := s.ChangeDatabaseConfig(by, d, func(p *DatabaseConfig) error { *p = c; return nil })
	return err
}

// Services and databases share one set of names, also when a file renames the
// primary service; and nothing links a service that is going away, which would
// keep it from ever being deleted.
func TestDatabaseMeetsServices(t *testing.T) {
	s, _ := open(t)
	p, err := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://github.com/a/b"})
	require(t, err == nil, "project: %v", err)
	_, made, err := s.CreateToken(Token{TeamID: DefaultTeam})
	require(t, err == nil, "token: %v", err)
	by := Actor{TokenID: made.ID, TeamID: made.TeamID}
	db, err := s.CreateDatabase(by, Database{ProjectID: p.ID, Name: "main", Engine: Postgres, Version: "18", Password: []byte("x")}, nil)
	require(t, err == nil, "database: %v", err)
	_, _, err = s.ApplyBlueprint(p.ID, "c1", []Declared{{Name: "main", Type: TypeWeb}}, nil)
	require(t, errors.Is(err, ErrExists), "a file renamed the primary service to a database's name: %v", err)

	svc, err := s.CreateService(Service{ProjectID: p.ID, Name: "api", Type: TypePrivate})
	require(t, err == nil, "service: %v", err)
	require(t, s.MarkServiceDeleting(svc.ID) == nil, "mark")
	require(t, errors.Is(s.SetLink(by, svc, db, "DATABASE_URL", "url"), ErrNotFound), "linked a service that is being deleted")
	_, err = s.CreateDatabase(by, Database{ProjectID: p.ID, Name: "other", Engine: Redis, Version: "8", Password: []byte("x")}, []string{svc.ID})
	require(t, errors.Is(err, ErrNotFound), "a new database linked it: %v", err)
	require(t, s.DeleteService(svc.ID) == nil, "it cannot be deleted any more")
}
