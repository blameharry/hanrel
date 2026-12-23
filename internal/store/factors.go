package store

import (
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// MaxPasskeys is how many passkeys one user can have.
const MaxPasskeys = 20

// Passkey is a WebAuthn credential of a user. Credential is the library's
// JSON record.
type Passkey struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Credential []byte     `json:"-"`
	CreatedAt  time.Time  `json:"createdAt"`
	UsedAt     *time.Time `json:"usedAt"`
}

// SetTOTP turns TOTP on with a sealed secret, step being the code just used
// to confirm it, or off with a nil secret.
func (s *Store) SetTOTP(userID string, sealed []byte, step int64) error {
	return mustAffect(s.db.Exec(`UPDATE users SET totp_secret = ?, totp_step = ? WHERE id = ?`, sealed, step, userID))
}

// UseTOTPStep marks the code of a time step used and reports whether it
// still was unused: a code works once, and none older than the last one does.
func (s *Store) UseTOTPStep(userID string, step int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE users SET totp_step = ? WHERE id = ? AND totp_step < ? AND totp_secret IS NOT NULL`, step, userID, step)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// AddPasskey stores a credential. ErrExists means it is registered already
// or the user has MaxPasskeys.
func (s *Store) AddPasskey(userID, name string, credentialID, credential []byte) error {
	err := mustAffect(s.db.Exec(`INSERT INTO passkeys (id, user_id, credential_id, name, credential, created_at)
SELECT ?, ?, ?, ?, ?, ? WHERE (SELECT COUNT(*) FROM passkeys WHERE user_id = ?) < ?`,
		newID("pk_"), userID, hex.EncodeToString(credentialID), name, string(credential), now(), userID, MaxPasskeys))
	if err == ErrNotFound || (err != nil && strings.Contains(err.Error(), "UNIQUE")) {
		return ErrExists
	}
	return err
}

// Passkeys returns a user's passkeys, oldest first.
func (s *Store) Passkeys(userID string) ([]Passkey, error) {
	rows, err := s.db.Query(`SELECT id, name, credential, created_at, used_at FROM passkeys WHERE user_id = ? ORDER BY created_at, rowid`, userID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read-only cursor; rows.Err() reports iteration errors
	out := []Passkey{}
	for rows.Next() {
		var p Passkey
		var at, used int64
		if err := rows.Scan(&p.ID, &p.Name, &p.Credential, &at, &used); err != nil {
			return nil, err
		}
		p.CreatedAt = time.Unix(0, at)
		if used != 0 {
			u := time.Unix(0, used)
			p.UsedAt = &u
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// UsePasskey saves a credential after a login with it: its sign counter moved.
func (s *Store) UsePasskey(userID string, credentialID, credential []byte) error {
	return mustAffect(s.db.Exec(`UPDATE passkeys SET credential = ?, used_at = ? WHERE user_id = ? AND credential_id = ?`, string(credential), now(), userID, hex.EncodeToString(credentialID)))
}

func (s *Store) DeletePasskey(userID, id string) error {
	return mustAffect(s.db.Exec(`DELETE FROM passkeys WHERE id = ? AND user_id = ?`, id, userID))
}

// SetGitHub links a user to a GitHub account by its immutable id, or unlinks
// with 0. An account linked to someone else is ErrExists.
func (s *Store) SetGitHub(userID string, id int64, login string) error {
	err := mustAffect(s.db.Exec(`UPDATE users SET github_id = ?, github_login = ? WHERE id = ?`, id, login, userID))
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return ErrExists
	}
	if err != nil {
		return fmt.Errorf("link github: %w", err)
	}
	return nil
}

// UserByGitHub finds the user linked to a GitHub account.
func (s *Store) UserByGitHub(id int64) (User, error) {
	if id <= 0 {
		return User{}, ErrNotFound
	}
	return scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users WHERE github_id = ?`, id))
}
