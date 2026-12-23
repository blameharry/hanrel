package data

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

// previewIDRe is a preview's ID as the store makes it. It names a role and a
// database in SQL, so anything else is refused rather than quoted.
var previewIDRe = regexp.MustCompile(`^pv_[0-9a-f]{24}$`)

// PreviewConn is the address of a preview's own database and role on db's
// Postgres server, on network, recording them if they are new. ReadyPreview
// makes them. Nothing on the server is touched, so a deploy can be prepared
// while the server is busy.
func (m *Manager) PreviewConn(db store.Database, pv store.Preview, network string) (deploy.Conn, error) {
	if !previewIDRe.MatchString(pv.ID) || pv.ProjectID != db.ProjectID {
		return deploy.Conn{}, errors.New("not a preview of the database's project")
	}
	if db.Engine != store.Postgres {
		return deploy.Conn{}, fmt.Errorf("previews get no %s database", db.Engine)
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
	return deploy.Conn{Engine: db.Engine, Host: db.Name, Port: 5432, User: pv.ID, Password: string(plain), Database: pv.ID}, nil
}

// ReadyPreview makes every database PreviewConn recorded for a preview that is
// not made yet, and puts their servers on its network. The role can connect to
// its own database only: not production's, not another preview's. A new one is
// filled from production's newest backup if the database's config says so and
// the preview is not a fork's. It may be called again at any time: a database
// that is there keeps its data.
func (m *Manager) ReadyPreview(ctx context.Context, pv store.Preview) error {
	pds, err := m.Store.PreviewDatabases(pv.ID, "")
	if err != nil {
		return err
	}
	for _, pd := range pds {
		if err := m.readyPreview(ctx, pv, pd); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) readyPreview(ctx context.Context, pv store.Preview, pd store.PreviewDatabase) error {
	defer m.lock(pd.DatabaseID)()
	db, err := m.Store.GetDatabase(pv.ProjectID, pd.DatabaseID)
	if err != nil {
		return fmt.Errorf("the preview's database server: %w", err)
	}
	if db.Status != store.DBAvailable {
		return fmt.Errorf("database %s is %s", db.Name, db.Status)
	}
	if pd, err = m.Store.AddPreviewDatabase(pd); err != nil { // reads it again, under the lock
		return err
	}
	if !pd.Ready {
		plain, err := secrets.Open(m.Key, pd.Password)
		if err != nil {
			return fmt.Errorf("password: %w", err)
		}
		if err := m.makePreview(ctx, db, pd, string(plain), db.Config.PreviewCopy && !pv.Fork); err != nil {
			return errors.New(redact(err.Error(), string(plain)))
		}
	}
	if err := m.Runner.EnsureNetwork(ctx, pd.Network); err != nil {
		return err
	}
	return m.Runner.ConnectNetwork(ctx, Container(db.ID), pd.Network, db.Name)
}

// ResetPreview has a preview's databases made again by the next ReadyPreview:
// a seed command failed halfway through them.
func (m *Manager) ResetPreview(previewID string) error {
	pds, err := m.Store.PreviewDatabases(previewID, "")
	var errs []error
	for _, pd := range pds {
		errs = append(errs, m.Store.SetPreviewDatabaseReady(pd, false))
	}
	return errors.Join(append(errs, err)...)
}

// DetachPreview takes the database servers off a stopped preview's network, so
// that can be removed. The data stays; ReadyPreview connects them again.
func (m *Manager) DetachPreview(ctx context.Context, previewID string) error {
	pds, err := m.Store.PreviewDatabases(previewID, "")
	if err != nil {
		return err
	}
	var errs []error
	for _, pd := range pds {
		unlock := m.lock(pd.DatabaseID)
		errs = append(errs, m.Runner.DisconnectNetwork(ctx, Container(pd.DatabaseID), pd.Network))
		unlock()
	}
	return errors.Join(errs...)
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
	return m.Store.SetPreviewDatabaseReady(pd, true)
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

// sweepPreviews drops what a teardown that failed or was cut off left.
func (m *Manager) sweepPreviews(ctx context.Context) error {
	pds, err := m.Store.PreviewDatabases("", "")
	if err != nil {
		return err
	}
	var errs []error
	for _, pd := range pds {
		pv, err := m.Store.PreviewByID(pd.PreviewID)
		if err == nil && pv.State == "closed" {
			err = m.dropPreview(ctx, pd)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (m *Manager) dropPreview(ctx context.Context, pd store.PreviewDatabase) error {
	defer m.lock(pd.DatabaseID)()
	all, err := m.Store.PreviewDatabases("", pd.DatabaseID)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(all, func(x store.PreviewDatabase) bool { return x.PreviewID == pd.PreviewID }) {
		return nil // dropped meanwhile, or its server was deleted
	}
	if err := m.Runner.Exec(ctx, Container(pd.DatabaseID), psql(`DROP DATABASE IF EXISTS `+pd.PreviewID+` WITH (FORCE);
DROP ROLE IF EXISTS `+pd.PreviewID+`;
`)); err != nil {
		return err
	}
	if err := m.Runner.DisconnectNetwork(ctx, Container(pd.DatabaseID), pd.Network); err != nil {
		return err
	}
	return m.Store.DeletePreviewDatabase(pd)
}

// reconnect puts a server back on the networks of its running previews: a
// recreated container is only on the project's.
func (m *Manager) reconnect(ctx context.Context, db store.Database) error {
	pds, err := m.Store.PreviewDatabases("", db.ID)
	if err != nil {
		return err
	}
	for _, pd := range pds {
		pv, err := m.Store.PreviewByID(pd.PreviewID)
		if err != nil {
			return err
		}
		if pv.State != "active" || !pd.Ready {
			continue
		}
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
