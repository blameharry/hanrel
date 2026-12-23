package data

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

// Reasons a volume is set aside.
const (
	AsideReplaced   = "replaced"   // a restore put another in its place; it holds the older data
	AsideUnfinished = "unfinished" // a first start that did not finish left it
	AsideData       = "data"       // it holds a database's data, and is not the one in use
)

// AsideVolume is a volume of a database that the database does not use.
// Nothing but a restore of Redis, the deletion of the database and an owner
// (DeleteVolume) removes one.
type AsideVolume struct {
	Name      string    `json:"name"`
	Reason    string    `json:"reason"`
	SizeBytes *int64    `json:"sizeBytes"` // nil if Docker does not know
	CreatedAt time.Time `json:"createdAt"`
}

// ErrInUse means the volume is the database's own.
var ErrInUse = errors.New("the database uses this volume")

// ErrLastCopy means no other volume holds the database's data as it is now, so
// even an older copy may be all there is.
var ErrLastCopy = errors.New("no other volume is known to hold this database's current data; restore a backup into the database, or delete the database")

// AsideVolumes lists the volumes db has set aside.
func (m *Manager) AsideVolumes(ctx context.Context, db store.Database) ([]AsideVolume, error) {
	out := []AsideVolume{}
	err := m.eachVolume(ctx, db.ID, func(name string, state runtime.VolumeState) error {
		v := AsideVolume{Name: name}
		switch state {
		case runtime.VolumeReplaced:
			v.Reason = AsideReplaced
		case runtime.VolumeInitialized:
			v.Reason = AsideData
		case runtime.VolumeUnmarked:
			v.Reason = AsideUnfinished
		case runtime.VolumeMissing:
			return nil
		}
		if name != db.Volume {
			out = append(out, v)
		}
		return nil
	})
	if err != nil || len(out) == 0 {
		return out, err
	}
	infos, err := m.Runner.VolumeInfos(ctx)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if info, ok := infos[out[i].Name]; ok {
			out[i].CreatedAt = info.CreatedAt
			if info.Size >= 0 {
				out[i].SizeBytes = &info.Size
			}
		}
	}
	return out, nil
}

// DeleteVolume removes one volume db has set aside, for good. It refuses the
// one in use (ErrInUse), the last that holds the data (ErrLastCopy), and any
// while something else is at work on the database (store.ErrBusy). A database
// that had failed is then tried again, since what stood in its way may be gone.
func (m *Manager) DeleteVolume(ctx context.Context, by store.Actor, db store.Database, name string) error {
	unlock, ok := m.tryLock(db.ID) // held to the end: the row's volume changes only under it
	if !ok {
		return store.ErrBusy
	}
	defer unlock()
	names, err := m.volumes(ctx, db.ID)
	if err != nil {
		return err
	}
	if !slices.Contains(names, name) {
		return store.ErrNotFound
	}
	states := map[string]runtime.VolumeState{}
	if err := m.eachVolume(ctx, db.ID, func(name string, state runtime.VolumeState) error {
		states[name] = state
		return nil
	}); err != nil {
		return err
	}
	// The caller's rights and the row as they are now, after that wait.
	if db, err = m.Store.IdleDatabase(by, db); err != nil {
		return err
	}
	if name == db.Volume {
		return ErrInUse
	}
	held := states[name] == runtime.VolumeInitialized || states[name] == runtime.VolumeReplaced
	delete(states, name)
	if held && !slices.Contains(slices.Collect(maps.Values(states)), runtime.VolumeInitialized) {
		return ErrLastCopy
	}
	if err := m.Runner.RemoveVolume(ctx, name); err != nil {
		return err
	}
	if db.Status == store.DBFailed {
		m.background(func(ctx context.Context) { _ = m.bringUp(ctx, db.ID, db.ProjectID) }) // on record
	}
	return nil
}
