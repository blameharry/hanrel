package serve

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/blameharry/hanrel/internal/api"
	"github.com/blameharry/hanrel/internal/store"
)

// ErrTokenExists means a valid token exists, so none was created.
var ErrTokenExists = errors.New("a valid API token already exists")

// BootstrapToken creates an admin token (default team, every action, 90
// days) in the database under dataDir and returns its plaintext, which is
// stored nowhere. It works next to a running serve. Unless force is set it
// fails with ErrTokenExists while any valid token is left. Only the owner of
// the database may call it: root would leave root owned WAL files behind
// that lock serve out.
func BootstrapToken(dataDir string, force bool) (string, store.Token, error) {
	st, err := openOwned(dataDir)
	if err != nil {
		return "", store.Token{}, err
	}
	defer func() { _ = st.Close() }() // every write below has committed
	if !force {
		has, err := st.HasValidToken()
		if err != nil {
			return "", store.Token{}, err
		}
		if has {
			return "", store.Token{}, ErrTokenExists
		}
	}
	plain, saved, err := st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: api.AllActions()})
	if err != nil {
		return "", store.Token{}, err
	}
	if err := st.Audit(store.AuditEntry{TeamID: store.DefaultTeam, Actor: "local", Action: "tokens:bootstrap", Target: saved.ID, IP: "local"}); err != nil {
		// Fail closed: an unaudited token must not stay usable.
		return "", store.Token{}, errors.Join(err, st.RevokeToken(store.DefaultTeam, "", saved.ID))
	}
	return plain, saved, nil
}

// SetDNS stores the DNS provider token in the database under dataDir, which
// it creates if needed. It needs no API: a box in internal mode serves no
// HTTPS, its API included, until it has a provider, and again when a dead
// token let the wildcard expire. serve reads it at its next start.
func SetDNS(dataDir, provider, token string) error {
	v, err := api.DNSSetting(provider, token)
	if err != nil {
		return err
	}
	st, err := openOwned(dataDir)
	if errors.Is(err, os.ErrNotExist) {
		// Whatever is created here must belong to the user serve runs as.
		if err := checkCreator(dataDir, os.Geteuid()); err != nil {
			return err
		}
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return err
		}
		st, err = store.Open(filepath.Join(dataDir, "hanrel.db"))
	}
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }() // every write below has committed
	key, err := loadKey(st, filepath.Join(dataDir, "master.key"))
	if err != nil {
		return err
	}
	if err := st.Audit(store.AuditEntry{TeamID: store.DefaultTeam, Actor: "local", Action: "settings:dns", Target: provider, IP: "local"}); err != nil {
		return err
	}
	return st.SetSetting(key, store.SettingDNS, v)
}

// Snapshot copies the database under dataDir to the new file path, for
// hanrel update. See store.Snapshot.
func Snapshot(dataDir, path string) error {
	st, err := openOwned(dataDir)
	if err != nil {
		return err
	}
	return errors.Join(st.Snapshot(path), st.Close())
}

// openOwned opens the existing database under dataDir, only as its owner.
func openOwned(dataDir string) (*store.Store, error) {
	path := filepath.Join(dataDir, "hanrel.db")
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no hanrel database at %s: start hanrel serve once first (%w)", path, os.ErrNotExist)
	}
	if err != nil {
		return nil, err
	}
	if err := checkOwner(path, fi, os.Geteuid()); err != nil {
		return nil, err
	}
	return store.Open(path)
}

func checkOwner(path string, fi os.FileInfo, euid int) error {
	if s, ok := fi.Sys().(*syscall.Stat_t); ok && int(s.Uid) != euid {
		return fmt.Errorf("%s belongs to uid %d: run this as that user (sudo -u hanrel hanrel ...)", path, s.Uid)
	}
	return nil
}

// checkCreator reports whether euid may create the database in dataDir: only
// the directory's owner, and never root in a directory that does not exist
// yet. serve would be locked out of root's files.
func checkCreator(dataDir string, euid int) error {
	fi, err := os.Stat(dataDir)
	if errors.Is(err, os.ErrNotExist) {
		if euid == 0 {
			return fmt.Errorf("%s does not exist, and root would own it: run this as the user hanrel serve runs as", dataDir)
		}
		return nil
	}
	if err != nil {
		return err
	}
	return checkOwner(dataDir, fi, euid)
}
