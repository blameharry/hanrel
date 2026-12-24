package data

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

// Reconcile starts the databases and preview servers that should run and do
// not, one at a time in each project, in the background (deploy/reconcile.go
// has the whole of it). It passes over any that something is at work on.
func (m *Manager) Reconcile(ctx context.Context, now time.Time) {
	dbs, err := m.Store.ListDatabases("")
	var servers []store.PreviewServer
	if err == nil {
		servers, err = m.Store.PreviewServers()
	}
	var up map[string]bool
	if err == nil {
		up, err = m.up(ctx)
	}
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("compare the databases with Docker", "err", err)
		}
		return
	}
	down := map[string][]func(context.Context){}
	for _, db := range dbs {
		switch {
		case up[Container(db.ID)]:
			m.repairs.Up(db.ID, now)
		case db.Status == store.DBAvailable, db.Status == store.DBFailed && m.repairs.Tried(db.ID):
			down[db.ProjectID] = append(down[db.ProjectID], func(ctx context.Context) { m.repairDatabase(ctx, db, now) })
		}
	}
	for _, ps := range servers {
		if up[Container(ps.ID)] {
			m.repairs.Up(ps.ID, now)
		} else if ps.Ready && ps.Error == "" {
			down[ps.ProjectID] = append(down[ps.ProjectID], func(ctx context.Context) { m.repairServer(ctx, ps, now) })
		}
	}
	for p, fs := range down {
		m.once("repair "+p, func(ctx context.Context) {
			for _, f := range fs {
				if ctx.Err() == nil {
					f(ctx)
				}
			}
		})
	}
}

// Exited records why a database ended by itself. Docker starts it again within
// moments. It ignores every other container.
func (m *Manager) Exited(x runtime.Exits) {
	id := strings.TrimPrefix(x.Name, Container(""))
	if !strings.HasPrefix(id, "db_") {
		return
	}
	db, err := m.Store.DatabaseByID(id)
	if errors.Is(err, store.ErrNotFound) {
		return // of another hanrel on this Docker, or deleted
	}
	if err == nil {
		err = m.Store.RecordDatabaseRestarts(id, store.Restarts{Count: x.Count, At: x.At, Reason: deploy.DatabaseEnded(db.Config.MemoryMB, x)})
	}
	if err != nil {
		slog.Error("record the restart of a database", "database", id, "err", err)
	}
}

// up is every container that runs, or that Docker is restarting, by name.
func (m *Manager) up(ctx context.Context) (map[string]bool, error) {
	found, err := m.Runner.Containers(ctx)
	if err != nil {
		return nil, err
	}
	up := map[string]bool{}
	for _, c := range found {
		up[c.Name] = c.Up()
	}
	return up, nil
}

// stillDown reports whether id is down while nothing is at work on it, so that
// it is not hanrel that stopped it.
func (m *Manager) stillDown(ctx context.Context, id string) bool {
	unlock, ok := m.tryLock(id)
	if !ok {
		return false
	}
	defer unlock()
	up, err := m.up(ctx)
	return err == nil && !up[Container(id)]
}

func (m *Manager) turn(ctx context.Context, projectID, previewID string, start func(context.Context) error) error {
	if m.Turn == nil {
		return start(ctx)
	}
	return m.Turn(ctx, projectID, previewID, start)
}

func (m *Manager) repairDatabase(ctx context.Context, db store.Database, now time.Time) {
	all, err := m.Store.ListRestores(db.ID)
	if err != nil || (len(all) > 0 && unfinished(all[0])) || !m.stillDown(ctx, db.ID) || !m.repairs.Due(db.ID, now) {
		return
	}
	// bringUp reads the row again under the lock, records how it went, and does
	// nothing to one that runs or is being deleted.
	err = m.turn(ctx, db.ProjectID, "", func(ctx context.Context) error { return m.bringUp(ctx, db.ID, db.ProjectID) })
	m.repaired(ctx, now, "database", db.ProjectID, db.ID, err)
}

func (m *Manager) repairServer(ctx context.Context, ps store.PreviewServer, now time.Time) {
	m.mu.Lock()
	idle := m.idle[ps.ID]
	m.mu.Unlock()
	if needed, err := m.needed(ps); err != nil || !needed || idle || !m.stillDown(ctx, ps.ID) || !m.repairs.Due(ps.ID, now) {
		return
	}
	on, err := m.Store.ServerDatabases(ps.ID)
	if err != nil {
		return
	}
	// All of its awake previews in one try: the first starts the server, the
	// others only get their network back.
	var seen []string
	for _, p := range on {
		if slices.Contains(seen, p.PreviewID) || (m.Awake != nil && !m.Awake(ps.ProjectID, p.PreviewID)) {
			continue
		}
		seen = append(seen, p.PreviewID)
		var pv store.Preview
		if pv, err = m.Store.PreviewByID(p.PreviewID); err == nil && pv.State == "active" {
			err = m.turn(ctx, ps.ProjectID, pv.ID, func(ctx context.Context) error { return m.wakePostgres(ctx, ps.ID, pv) })
		}
		if err != nil {
			break
		}
	}
	if len(seen) > 0 {
		m.repaired(ctx, now, "the Postgres a project's previews share", ps.ProjectID, ps.ID, err)
	}
}

func (m *Manager) repaired(ctx context.Context, now time.Time, what, projectID, id string, err error) {
	if ctx.Err() != nil {
		return // shutting down
	}
	m.repairs.Try(id, now, err)
	switch {
	case deploy.Refused(err):
		slog.Error("a database is down, and this server does not let it start now", "what", what, "project", m.projectName(projectID), "id", id, "err", err)
	case err != nil:
		slog.Error("a database was down, and starting it again did not work", "what", what, "project", m.projectName(projectID), "id", id, "err", err, "next_try_in", m.repairs.Wait(id).String())
	default:
		slog.Warn("a database was down (its container was stopped or removed outside hanrel); it runs again", "what", what, "project", m.projectName(projectID), "id", id)
	}
}
