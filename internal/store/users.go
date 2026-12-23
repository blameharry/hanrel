package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// The roles a user can have in a team.
const (
	RoleOwner  = "owner"
	RoleMember = "member"
)

// AdminAction in a token's actions means every action of the running
// release, so an admin token gains the actions later releases add. Only the
// bootstrap path stores it; the API never grants it.
const AdminAction = "*"

// Session lifetimes: a session ends after SessionIdle without a request, and
// SessionMax after login whatever happens.
const (
	SessionIdle = 24 * time.Hour
	SessionMax  = 14 * 24 * time.Hour
)

type User struct {
	ID           string    `json:"id"`
	Email        string    `json:"email"`
	Name         string    `json:"name"`
	PasswordHash string    `json:"-"`
	CreatedAt    time.Time `json:"createdAt"`
	// TOTPSecret is sealed; nil means TOTP is off.
	TOTPSecret  []byte `json:"-"`
	TOTP        bool   `json:"totp"`
	GitHubLogin string `json:"githubLogin"`
}

// Membership is one team of a user.
type Membership struct {
	TeamID   string `json:"id"`
	TeamName string `json:"name"`
	Role     string `json:"role"`
}

// Session is an authenticated browser session. ReauthAt is zero until the
// user re-authenticates in it.
type Session struct {
	UserID    string
	CreatedAt time.Time
	ReauthAt  time.Time
}

const userCols = `id, email, name, password_hash, created_at, totp_secret, github_login`

func scanUser(row interface{ Scan(...any) error }) (User, error) {
	var u User
	var at int64
	err := row.Scan(&u.ID, &u.Email, &u.Name, &u.PasswordHash, &at, &u.TOTPSecret, &u.GitHubLogin)
	u.TOTP = u.TOTPSecret != nil
	u.CreatedAt = time.Unix(0, at)
	return u, notFound(err)
}

// HasUsers reports whether the box has any user, so the owner exists.
func (s *Store) HasUsers() (bool, error) {
	var has bool
	err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM users)`).Scan(&has)
	return has, err
}

// CreateOwner creates the box's first user as owner of the default team. It
// is ErrExists once any user exists, checked in the same transaction (which
// holds the write lock from its start), so only one caller can ever win.
func (s *Store) CreateOwner(email, name, passwordHash string) (User, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return User{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	var has bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM users)`).Scan(&has); err != nil {
		return User{}, err
	}
	if has {
		return User{}, ErrExists
	}
	u, err := createUser(tx, email, name, passwordHash)
	if err != nil {
		return User{}, err
	}
	if err := addMember(tx, u.ID, DefaultTeam, RoleOwner); err != nil {
		return User{}, err
	}
	return u, tx.Commit()
}

func createUser(tx *sql.Tx, email, name, passwordHash string) (User, error) {
	if email == "" || passwordHash == "" {
		return User{}, errors.New("create user: email and password hash required")
	}
	u := User{ID: newID("u_"), Email: email, Name: name, PasswordHash: passwordHash, CreatedAt: time.Now()}
	if _, err := tx.Exec(`INSERT INTO users (id, email, name, password_hash, created_at) VALUES (?, ?, ?, ?, ?)`, u.ID, u.Email, u.Name, u.PasswordHash, u.CreatedAt.UnixNano()); err != nil {
		return User{}, fmt.Errorf("create user: %w", err)
	}
	return u, nil
}

func addMember(tx *sql.Tx, userID, teamID, role string) error {
	_, err := tx.Exec(`INSERT INTO memberships (user_id, team_id, role, created_at) VALUES (?, ?, ?, ?)`, userID, teamID, role, now())
	return err
}

// UserByEmail finds a user by lower case email.
func (s *Store) UserByEmail(email string) (User, error) {
	return scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users WHERE email = ?`, email))
}

func (s *Store) UserByID(id string) (User, error) {
	return scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users WHERE id = ?`, id))
}

// Memberships returns the teams of a user, oldest membership first.
func (s *Store) Memberships(userID string) ([]Membership, error) {
	rows, err := s.db.Query(`SELECT m.team_id, t.name, m.role FROM memberships m JOIN teams t ON t.id = m.team_id WHERE m.user_id = ? ORDER BY m.created_at, m.rowid`, userID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := []Membership{}
	for rows.Next() {
		var m Membership
		if err := rows.Scan(&m.TeamID, &m.TeamName, &m.Role); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func newSecret() string {
	raw := make([]byte, 32)
	rand.Read(raw)
	return hex.EncodeToString(raw)
}

// CreateSession starts a session for a user under a new random id and
// returns the id, of which only the hash is stored. replaces, the session the
// browser presented (or ""), ends in the same transaction. passwordHash is
// the one the user had when the login was verified: if the password changed
// since, the login is void and the answer ErrNotFound.
func (s *Store) CreateSession(userID, passwordHash, replaces string) (string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	plain, t := newSecret(), time.Now()
	if _, err := tx.Exec(`DELETE FROM sessions WHERE hash = ? OR seen_at <= ? OR created_at <= ?`, hashToken(replaces), t.Add(-SessionIdle).UnixNano(), t.Add(-SessionMax).UnixNano()); err != nil {
		return "", err
	}
	if err := mustAffect(tx.Exec(`INSERT INTO sessions (hash, user_id, created_at, seen_at) SELECT ?, id, ?, ? FROM users WHERE id = ? AND password_hash = ?`,
		hashToken(plain), t.UnixNano(), t.UnixNano(), userID, passwordHash)); err != nil {
		return "", fmt.Errorf("create session: %w", err)
	}
	return plain, tx.Commit()
}

// AuthSession returns the live session with id plain, or ErrNotFound if it is
// unknown, idle too long or too old. touch counts this as activity (written
// at most once a minute).
func (s *Store) AuthSession(plain string, touch bool) (Session, error) {
	var x Session
	var created, seen, reauth int64
	t, hash := time.Now(), hashToken(plain)
	err := s.db.QueryRow(`SELECT user_id, created_at, seen_at, reauth_at FROM sessions WHERE hash = ? AND seen_at > ? AND created_at > ?`,
		hash, t.Add(-SessionIdle).UnixNano(), t.Add(-SessionMax).UnixNano()).Scan(&x.UserID, &created, &seen, &reauth)
	if err != nil {
		return Session{}, notFound(err)
	}
	x.CreatedAt = time.Unix(0, created)
	if reauth != 0 {
		x.ReauthAt = time.Unix(0, reauth)
	}
	if touch && t.Sub(time.Unix(0, seen)) > time.Minute {
		if _, err := s.db.Exec(`UPDATE sessions SET seen_at = ? WHERE hash = ?`, t.UnixNano(), hash); err != nil {
			return Session{}, err
		}
	}
	return x, nil
}

// ReauthSession records a re-auth in session plain and moves it to a new id,
// so whoever else holds the old id is signed out instead of gaining the
// re-auth. The session's age does not reset.
func (s *Store) ReauthSession(plain string) (string, error) {
	next, t := newSecret(), now()
	return next, mustAffect(s.db.Exec(`UPDATE sessions SET hash = ?, reauth_at = ?, seen_at = ? WHERE hash = ?`, hashToken(next), t, t, hashToken(plain)))
}

// EndSession deletes session plain; an unknown one is not an error.
func (s *Store) EndSession(plain string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE hash = ?`, hashToken(plain))
	return err
}

// EndOtherSessions deletes every session of a user but keep.
func (s *Store) EndOtherSessions(userID, keep string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE user_id = ? AND hash != ?`, userID, hashToken(keep))
	return err
}

// SetPassword replaces the actor's password hash, ends every other session of
// theirs and cancels a pending reset link, in one transaction.
func (s *Store) SetPassword(a Actor, passwordHash string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if err := a.check(tx); err != nil {
		return err
	}
	if err := mustAffect(tx.Exec(`UPDATE users SET password_hash = ? WHERE id = ?`, passwordHash, a.UserID)); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id = ? AND hash != ?`, a.UserID, hashToken(a.Session)); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM resets WHERE user_id = ?`, a.UserID); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateTokenAs is CreateToken for an actor who must still be allowed to.
func (s *Store) CreateTokenAs(a Actor, t Token) (plaintext string, saved Token, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", Token{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if err := a.check(tx); err != nil {
		return "", Token{}, err
	}
	if plaintext, saved, err = createToken(tx, t); err != nil {
		return "", Token{}, err
	}
	return plaintext, saved, tx.Commit()
}

// RevokeUserToken is RevokeToken limited to the tokens a user made.
func (s *Store) RevokeUserToken(teamID, projectID, userID, id string) error {
	return mustAffect(s.db.Exec(`UPDATE tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ? AND team_id = ? AND user_id = ? AND (? = '' OR project_id = ?)`,
		now(), id, teamID, userID, projectID, projectID))
}

// AuditAll appends entries together: all or none.
func (s *Store) AuditAll(es []AuditEntry) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	for _, e := range es {
		if err := audit(tx, e); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// phase1Actions is every action the first release had. Each bootstrap token
// ever minted holds at least these.
var phase1Actions = []string{
	"projects:create", "projects:read", "deploys:create", "deploys:read", "deploys:rollback",
	"env:write", "logs:read", "tokens:create", "audit:read",
}

// migrateTokens adds tokens.user_id and, once, turns the bootstrap tokens of
// older releases into admin tokens (AdminAction): they were minted with every
// action of their release and should keep meaning that. They are recognised
// strictly: unscoped, default team, every Phase 1 action, and no
// tokens:create audit entry, which every token minted through the API has.
// So no token anyone asked the API for gains anything here.
func migrateTokens(db *sql.DB) error {
	if ok, err := hasColumn(db, "tokens", "user_id"); err != nil || ok {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if _, err := tx.Exec(`ALTER TABLE tokens ADD COLUMN user_id TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT id, actions FROM tokens WHERE team_id = ? AND project_id = '' AND id NOT IN (SELECT target FROM audit WHERE action = 'tokens:create')`, DefaultTeam)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	var admin []string
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		var actions []string
		if err := json.Unmarshal([]byte(raw), &actions); err != nil {
			return fmt.Errorf("token actions: %w", err)
		}
		if !slices.ContainsFunc(phase1Actions, func(a string) bool { return !slices.Contains(actions, a) }) {
			admin = append(admin, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range admin {
		if _, err := tx.Exec(`UPDATE tokens SET actions = ? WHERE id = ?`, `["`+AdminAction+`"]`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
