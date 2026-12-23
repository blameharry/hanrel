package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ErrLastOwner refuses a change that would leave a team without an owner.
var ErrLastOwner = errors.New("a team needs at least one owner")

// How long the links an owner hands out work.
const (
	InviteTTL = 7 * 24 * time.Hour
	ResetTTL  = 24 * time.Hour
)

// Member is a user as a team sees them.
type Member struct {
	ID       string    `json:"id"`
	Email    string    `json:"email"`
	Name     string    `json:"name"`
	Role     string    `json:"role"`
	JoinedAt time.Time `json:"joinedAt"`
}

type Invite struct {
	ID        string    `json:"id"`
	TeamID    string    `json:"teamId"`
	TeamName  string    `json:"teamName"`
	Email     string    `json:"email"`
	Role      string    `json:"role"`
	CreatedBy string    `json:"createdBy"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// CreateTeamWithOwner creates a team owned by a user.
func (s *Store) CreateTeamWithOwner(name, userID string) (Membership, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Membership{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	id := newID("tm_")
	if _, err := tx.Exec(`INSERT INTO teams (id, name, created_at) VALUES (?, ?, ?)`, id, name, now()); err != nil {
		return Membership{}, err
	}
	if err := addMember(tx, userID, id, RoleOwner); err != nil {
		return Membership{}, err
	}
	return Membership{TeamID: id, TeamName: name, Role: RoleOwner}, tx.Commit()
}

func (s *Store) RenameTeam(teamID, name string) error {
	return mustAffect(s.db.Exec(`UPDATE teams SET name = ? WHERE id = ?`, name, teamID))
}

// Members returns a team's members, first to join first.
func (s *Store) Members(teamID string) ([]Member, error) {
	rows, err := s.db.Query(`SELECT u.id, u.email, u.name, m.role, m.created_at FROM memberships m JOIN users u ON u.id = m.user_id WHERE m.team_id = ? ORDER BY m.created_at, m.rowid`, teamID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := []Member{}
	for rows.Next() {
		var m Member
		var at int64
		if err := rows.Scan(&m.ID, &m.Email, &m.Name, &m.Role, &at); err != nil {
			return nil, err
		}
		m.JoinedAt = time.Unix(0, at)
		out = append(out, m)
	}
	return out, rows.Err()
}

// SetRole changes a member's role. Someone who stops being an owner loses
// the invites they made: those could otherwise still make owners.
func (s *Store) SetRole(teamID, userID, role string) error {
	return s.changeMember(teamID, userID, func(tx *sql.Tx) error {
		return mustAffect(tx.Exec(`UPDATE memberships SET role = ? WHERE team_id = ? AND user_id = ?`, role, teamID, userID))
	})
}

// RemoveMember takes a user out of a team and revokes the tokens they made
// there, so none comes back if they rejoin.
func (s *Store) RemoveMember(teamID, userID string) error {
	return s.changeMember(teamID, userID, func(tx *sql.Tx) error {
		if err := mustAffect(tx.Exec(`DELETE FROM memberships WHERE team_id = ? AND user_id = ?`, teamID, userID)); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE team_id = ? AND user_id = ?`, now(), teamID, userID)
		return err
	})
}

// changeMember runs change and undoes it if it leaves the team without an
// owner. The transaction holds the write lock from its start, so two owners
// removing each other cannot both succeed.
func (s *Store) changeMember(teamID, userID string, change func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if err := change(tx); err != nil {
		return err
	}
	var owners int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM memberships WHERE team_id = ? AND role = 'owner'`, teamID).Scan(&owners); err != nil {
		return err
	}
	if owners == 0 {
		return ErrLastOwner
	}
	if _, err := tx.Exec(`DELETE FROM invites WHERE team_id = ? AND created_by = ?
AND NOT EXISTS (SELECT 1 FROM memberships WHERE team_id = ? AND user_id = ? AND role = 'owner')`, teamID, userID, teamID, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateInvite makes a one-time invite, replacing a pending one for the same
// address, and returns the token of its link. Someone already in the team is
// ErrExists.
func (s *Store) CreateInvite(i Invite) (string, Invite, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", Invite{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	var in bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM memberships m JOIN users u ON u.id = m.user_id WHERE m.team_id = ? AND u.email = ?)`, i.TeamID, i.Email).Scan(&in); err != nil {
		return "", Invite{}, err
	}
	if in {
		return "", Invite{}, ErrExists
	}
	if _, err := tx.Exec(`DELETE FROM invites WHERE (team_id = ? AND email = ?) OR expires_at <= ?`, i.TeamID, i.Email, now()); err != nil {
		return "", Invite{}, err
	}
	plain := newSecret()
	i.ID, i.ExpiresAt = newID("i_"), time.Now().Add(InviteTTL)
	if _, err := tx.Exec(`INSERT INTO invites (id, hash, team_id, email, role, created_by, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		i.ID, hashToken(plain), i.TeamID, i.Email, i.Role, i.CreatedBy, now(), i.ExpiresAt.UnixNano()); err != nil {
		return "", Invite{}, fmt.Errorf("create invite: %w", err)
	}
	return plain, i, tx.Commit()
}

const inviteQuery = `SELECT i.id, i.team_id, t.name, i.email, i.role, i.created_by, i.expires_at FROM invites i JOIN teams t ON t.id = i.team_id `

func scanInvite(row interface{ Scan(...any) error }) (Invite, error) {
	var i Invite
	var exp int64
	err := row.Scan(&i.ID, &i.TeamID, &i.TeamName, &i.Email, &i.Role, &i.CreatedBy, &exp)
	i.ExpiresAt = time.Unix(0, exp)
	return i, notFound(err)
}

// Invites returns a team's pending invites, newest first.
func (s *Store) Invites(teamID string) ([]Invite, error) {
	rows, err := s.db.Query(inviteQuery+`WHERE i.team_id = ? AND i.expires_at > ? ORDER BY i.created_at DESC, i.rowid DESC`, teamID, now())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := []Invite{}
	for rows.Next() {
		i, err := scanInvite(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// InviteByToken returns the pending invite of a link.
func (s *Store) InviteByToken(plain string) (Invite, error) {
	return scanInvite(s.db.QueryRow(inviteQuery+`WHERE i.hash = ? AND i.expires_at > ?`, hashToken(plain), now()))
}

func (s *Store) DeleteInvite(teamID, id string) error {
	return mustAffect(s.db.Exec(`DELETE FROM invites WHERE id = ? AND team_id = ?`, id, teamID))
}

// AcceptInvite uses up the invite of a link and adds its address to the
// team: as userID when given, whose email must be the invited one, otherwise
// as a new user. ErrNotFound means the link is no longer good (or is for
// someone else); ErrExists that the new user's address got an account
// meanwhile, or the user is already in the team.
func (s *Store) AcceptInvite(plain, userID, name, passwordHash string) (User, Invite, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return User{}, Invite{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	i, err := scanInvite(tx.QueryRow(inviteQuery+`WHERE i.hash = ? AND i.expires_at > ?`, hashToken(plain), now()))
	if err != nil {
		return User{}, Invite{}, err
	}
	if _, err := tx.Exec(`DELETE FROM invites WHERE id = ?`, i.ID); err != nil {
		return User{}, Invite{}, err
	}
	u, err := scanUser(tx.QueryRow(`SELECT `+userCols+` FROM users WHERE email = ?`, i.Email))
	switch {
	case err != nil && !errors.Is(err, ErrNotFound):
		return User{}, Invite{}, err
	case userID != "" && (err != nil || u.ID != userID):
		return User{}, Invite{}, ErrNotFound
	case userID == "" && err == nil:
		return User{}, Invite{}, ErrExists
	case userID == "":
		if u, err = createUser(tx, i.Email, name, passwordHash); err != nil {
			return User{}, Invite{}, err
		}
	}
	var in bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM memberships WHERE team_id = ? AND user_id = ?)`, i.TeamID, u.ID).Scan(&in); err != nil {
		return User{}, Invite{}, err
	}
	if in {
		return User{}, Invite{}, ErrExists
	}
	if err := addMember(tx, u.ID, i.TeamID, i.Role); err != nil {
		return User{}, Invite{}, err
	}
	return u, i, tx.Commit()
}

// CreateReset makes a user's one-time reset link, replacing an earlier one,
// and returns its token.
func (s *Store) CreateReset(userID string) (string, time.Time, error) {
	plain, exp := newSecret(), time.Now().Add(ResetTTL)
	_, err := s.db.Exec(`INSERT INTO resets (user_id, hash, expires_at) VALUES (?, ?, ?) ON CONFLICT (user_id) DO UPDATE SET hash = excluded.hash, expires_at = excluded.expires_at`,
		userID, hashToken(plain), exp.UnixNano())
	return plain, exp, err
}

// ResetByToken returns the user a reset link is for.
func (s *Store) ResetByToken(plain string) (User, error) {
	return scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users WHERE id = (SELECT user_id FROM resets WHERE hash = ? AND expires_at > ?)`, hashToken(plain), now()))
}

// UseReset uses up a reset link: the user gets the new password, every
// session ends, and TOTP, passkeys and the GitHub link are removed. Whoever
// is locked out may have lost those too, and if someone else got into the
// account this puts them out.
func (s *Store) UseReset(plain, passwordHash string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	var id string
	if err := tx.QueryRow(`DELETE FROM resets WHERE hash = ? AND expires_at > ? RETURNING user_id`, hashToken(plain), now()).Scan(&id); err != nil {
		return notFound(err)
	}
	if _, err := tx.Exec(`UPDATE users SET password_hash = ?, totp_secret = NULL, github_id = 0, github_login = '' WHERE id = ?`, passwordHash, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM passkeys WHERE user_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// TokenInfo is a token as the token list shows it. CreatedAt is nil for one
// made by an older release.
type TokenInfo struct {
	Token
	UserName  string     `json:"userName"`
	CreatedAt *time.Time `json:"createdAt"`
}

// ListTokens returns the usable tokens of a team, newest first, limited to
// one project's and one user's when those are not empty.
func (s *Store) ListTokens(teamID, projectID, userID string) ([]TokenInfo, error) {
	rows, err := s.db.Query(`SELECT t.id, t.team_id, t.project_id, t.actions, t.expires_at, t.user_id, t.name, t.created_at, COALESCE(u.name, '')
FROM tokens t LEFT JOIN users u ON u.id = t.user_id
WHERE t.team_id = ? AND (? = '' OR t.project_id = ?) AND (? = '' OR t.user_id = ?) AND t.revoked_at IS NULL AND t.expires_at > ?
ORDER BY t.created_at DESC, t.rowid DESC`, teamID, projectID, projectID, userID, userID, now())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := []TokenInfo{}
	for rows.Next() {
		var t TokenInfo
		var actions string
		var exp, at int64
		if err := rows.Scan(&t.ID, &t.TeamID, &t.ProjectID, &actions, &exp, &t.UserID, &t.Name, &at, &t.UserName); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(actions), &t.Actions); err != nil {
			return nil, fmt.Errorf("token actions: %w", err)
		}
		t.ExpiresAt = time.Unix(0, exp)
		if at != 0 {
			c := time.Unix(0, at)
			t.CreatedAt = &c
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DeleteEnv removes a key from one environment of a project.
func (s *Store) DeleteEnv(projectID, environment, key string) error {
	if err := checkEnvironment(environment); err != nil {
		return err
	}
	return mustAffect(s.db.Exec(`DELETE FROM env WHERE project_id = ? AND environment = ? AND key = ?`, projectID, environment, key))
}

// RevokeUserToken is RevokeToken limited to the tokens a user made.
func (s *Store) RevokeUserToken(teamID, projectID, userID, id string) error {
	return mustAffect(s.db.Exec(`UPDATE tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ? AND team_id = ? AND user_id = ? AND (? = '' OR project_id = ?)`,
		now(), id, teamID, userID, projectID, projectID))
}
