package store

import (
	"errors"
	"time"
)

// ErrActor means whoever asked for a write may no longer make it: they
// signed out, lost their role or their token since the request was authorized.
var ErrActor = errors.New("no longer allowed")

// Actor is who asks for a privileged write. The write checks it again inside
// its own transaction, which holds the write lock from its start, so a
// demotion, removal, sign out or revocation that committed first always wins.
type Actor struct {
	// Session is the browser session's id, or "" with a token.
	Session string
	// TokenID is the API token, or "" with a session.
	TokenID string
	UserID  string
	// TeamID and Role are the membership the write needs: RoleOwner, or
	// RoleMember for either role. "" needs none.
	TeamID, Role string
}

func (a Actor) check(q querier) error {
	t := time.Now()
	var ok bool
	switch {
	case a.Session != "":
		if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM sessions WHERE hash = ? AND user_id = ? AND seen_at > ? AND created_at > ?)`,
			hashToken(a.Session), a.UserID, t.Add(-SessionIdle).UnixNano(), t.Add(-SessionMax).UnixNano()).Scan(&ok); err != nil {
			return err
		}
	case a.TokenID != "":
		if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM tokens WHERE id = ? AND user_id = ? AND revoked_at IS NULL AND expires_at > ?)`,
			a.TokenID, a.UserID, t.UnixNano()).Scan(&ok); err != nil {
			return err
		}
	}
	if !ok {
		return ErrActor
	}
	if a.Role == "" || a.UserID == "" { // a token of no user answers for itself
		return nil
	}
	if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM memberships WHERE user_id = ? AND team_id = ? AND (role = ? OR ? = 'member'))`,
		a.UserID, a.TeamID, a.Role, a.Role).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return ErrActor
	}
	return nil
}

// Allowed checks an actor outside a write, for a handler that spent a while
// on a call to GitHub since the request was authorized.
func (s *Store) Allowed(a Actor) error { return a.check(s.db) }
