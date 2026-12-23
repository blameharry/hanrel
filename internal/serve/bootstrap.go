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

// openOwned opens the existing database under dataDir, only as its owner.
func openOwned(dataDir string) (*store.Store, error) {
	path := filepath.Join(dataDir, "hanrel.db")
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no hanrel database at %s: start hanrel serve once first", path)
	}
	if err != nil {
		return nil, err
	}
	if s, ok := fi.Sys().(*syscall.Stat_t); ok && int(s.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("%s belongs to uid %d: run this as that user (sudo -u hanrel hanrel ...)", path, s.Uid)
	}
	return store.Open(path)
}
