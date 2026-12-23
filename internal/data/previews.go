package data

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

// previewIDRe is a preview's ID as the store makes it. It names a role and a
// database in SQL, so anything else is refused rather than quoted.
var previewIDRe = regexp.MustCompile(`^pv_[0-9a-f]{24}$`)

// EnsurePreview gives a preview its own database and role on db's Postgres
// server, puts the server on the preview's network, and returns the address.
// The role can connect to that database only: not production's, not another
// preview's. With copyData a new one is filled from the newest backup of
// production; the caller never asks that for a fork. It may be called again
// at any time, and a preview that has its database keeps its data.
func (m *Manager) EnsurePreview(ctx context.Context, db store.Database, pv store.Preview, network string, copyData bool) (deploy.Conn, error) {
	if !previewIDRe.MatchString(pv.ID) || pv.ProjectID != db.ProjectID {
		return deploy.Conn{}, errors.New("not a preview of the database's project")
	}
	if copyData && pv.Fork {
		return deploy.Conn{}, errors.New("a fork's preview never gets production data")
	}
	defer m.lock(db.ID)()
	db, err := m.Store.GetDatabase(db.ProjectID, db.ID)
	if err != nil {
		return deploy.Conn{}, err
	}
	if db.Engine != store.Postgres || db.Status != store.DBAvailable {
		return deploy.Conn{}, fmt.Errorf("database %s is not an available Postgres", db.Name)
	}
	raw := make([]byte, 24)
	rand.Read(raw)
	sealed, err := secrets.Seal(m.Key, []byte(hex.EncodeToString(raw)))
	if err != nil {
		return deploy.Conn{}, err
	}
	pd, err := m.Store.AddPreviewDatabase(store.PreviewDatabase{PreviewID: pv.ID, DatabaseID: db.ID, Password: sealed, Network: network})
	if err != nil {
		return deploy.Conn{}, err
	}
	plain, err := secrets.Open(m.Key, pd.Password)
	if err != nil {
		return deploy.Conn{}, fmt.Errorf("password: %w", err)
	}
	password := string(plain)
	if !pd.Ready {
		if err := m.makePreview(ctx, db, pd, password, copyData); err != nil {
			return deploy.Conn{}, errors.New(redact(err.Error(), password))
		}
	}
	if err := m.Runner.ConnectNetwork(ctx, Container(db.ID), pd.Network, db.Name); err != nil {
		return deploy.Conn{}, err
	}
	return deploy.Conn{Engine: db.Engine, Host: db.Name, Port: 5432, User: pv.ID, Password: password, Database: pv.ID}, nil
}

// makePreview starts from nothing each time, so one cut off halfway through a
// copy is never taken for whole.
func (m *Manager) makePreview(ctx context.Context, db store.Database, pd store.PreviewDatabase, password string, copyData bool) error {
	pw, err := sqlSecret(password)
	if err != nil {
		return err
	}
	id := pd.PreviewID
	if err := m.Runner.Exec(ctx, Container(db.ID), psql(`DROP DATABASE IF EXISTS `+id+` WITH (FORCE);
DROP ROLE IF EXISTS `+id+`;
CREATE ROLE `+id+` LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS CONNECTION LIMIT 20 PASSWORD `+pw+`;
CREATE DATABASE `+id+` OWNER `+id+`;
REVOKE ALL ON DATABASE `+id+` FROM PUBLIC;
`)); err != nil {
		return fmt.Errorf("create the preview's database: %w", err)
	}
	if copyData {
		b, err := m.newest(db)
		if err != nil {
			return err
		}
		f, done, err := m.open(ctx, b)
		if err != nil {
			return fmt.Errorf("copy production's data: %w", err)
		}
		defer done()
		if err := m.Runner.Exec(ctx, Container(db.ID), restoreCommand(id, id, f)); err != nil {
			return fmt.Errorf("copy production's data: %w", err)
		}
	}
	return m.Store.PreviewDatabaseReady(pd)
}

// newest is the latest good backup of db.
func (m *Manager) newest(db store.Database) (store.Backup, error) {
	all, err := m.Store.ListBackups(db.ProjectID, db.ID)
	if err != nil {
		return store.Backup{}, err
	}
	for _, b := range all {
		if b.Status == store.BackupDone {
			return b, nil
		}
	}
	return store.Backup{}, fmt.Errorf("copy production's data: database %s has no backup yet", db.Name)
}

// DropPreview removes everything a preview has on the project's database
// servers. What fails stays on record for the next call.
func (m *Manager) DropPreview(ctx context.Context, previewID string) error {
	if !previewIDRe.MatchString(previewID) {
		return errors.New("not a preview ID")
	}
	pds, err := m.Store.PreviewDatabases(previewID, "")
	if err != nil {
		return err
	}
	var errs []error
	for _, pd := range pds {
		if err := m.dropPreview(ctx, pd); err != nil {
			errs = append(errs, fmt.Errorf("drop the preview's database: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) dropPreview(ctx context.Context, pd store.PreviewDatabase) error {
	defer m.lock(pd.DatabaseID)()
	all, err := m.Store.PreviewDatabases("", pd.DatabaseID)
	if err != nil {
		return err
	}
	here, shared := false, false
	for _, x := range all {
		here = here || x.PreviewID == pd.PreviewID
		shared = shared || (x.PreviewID != pd.PreviewID && x.Network == pd.Network)
	}
	if !here {
		return nil // dropped meanwhile, or its server was deleted
	}
	if err := m.Runner.Exec(ctx, Container(pd.DatabaseID), psql(`DROP DATABASE IF EXISTS `+pd.PreviewID+` WITH (FORCE);
DROP ROLE IF EXISTS `+pd.PreviewID+`;
`)); err != nil {
		return err
	}
	if !shared {
		if err := m.Runner.DisconnectNetwork(ctx, Container(pd.DatabaseID), pd.Network); err != nil {
			return err
		}
	}
	return m.Store.DeletePreviewDatabase(pd)
}

// reconnect puts a server back on its previews' networks: a recreated
// container is only on the project's.
func (m *Manager) reconnect(ctx context.Context, db store.Database) error {
	pds, err := m.Store.PreviewDatabases("", db.ID)
	if err != nil {
		return err
	}
	for _, pd := range pds {
		if err := m.Runner.EnsureNetwork(ctx, pd.Network); err != nil {
			return err
		}
		if err := m.Runner.ConnectNetwork(ctx, Container(db.ID), pd.Network, db.Name); err != nil {
			return err
		}
	}
	return nil
}

// restoreCommand loads a dump into database as role, never as the superuser: a
// dump runs the app's own functions while it loads. All of it, or nothing.
func restoreCommand(role, database string, dump io.Reader) runtime.ExecSpec {
	return runtime.ExecSpec{
		Cmd:   []string{"pg_restore", "-w", "-U", role, "-d", database, "--no-owner", "--no-acl", "--exit-on-error", "--single-transaction"},
		Stdin: dump,
	}
}
