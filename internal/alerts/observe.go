package alerts

import (
	"net/url"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/store"
)

// noWake is the title of an app that sleeps and cannot be woken.
const noWake = "App does not wake"

type state int

const (
	off     state = iota // gone or meant to be off
	unknown              // between two states, as while it is being deployed
	fine
	bad
)

// sight is how one thing is now. at is when it last happened, zero for what
// goes on rather than happens, and count how often, 0 if nobody counted.
type sight struct {
	store.Alert
	state state
	at    time.Time
	count int
}

// observe returns how everything is that can have an alert, by its key. open is
// the title of what has one now.
func (m *Manager) observe(now time.Time, open map[string]string) (map[string]sight, error) {
	out := map[string]sight{}
	services, err := m.Store.ServiceStates()
	if err != nil {
		return nil, err
	}
	for _, x := range services {
		base := store.Alert{TeamID: x.TeamID, ProjectID: x.ProjectID, Preview: x.PreviewID != "", Subject: x.Project + " / " + x.Service}
		if x.PreviewID != "" {
			base.Subject += " (preview of " + x.Branch + ")"
		}
		project := "/projects/" + url.PathEscape(x.Project)
		slot := x.ServiceID + "/" + x.PreviewID

		s := sight{Alert: base, at: x.Latest.At}
		s.Kind, s.Title, s.Path = KindDeploy, "Deploy failed", project+"/deploys/"+x.Latest.ID
		switch x.Latest.Status {
		case "failed":
			s.state, s.Reason = bad, clean(x.Latest.Error, maxReason)
			switch {
			case x.LiveID != "":
				s.Reason = stop(s.Reason) + " The version before it is still live."
			case x.PreviewID != "":
				s.Reason = stop(s.Reason) + " No version of it is live."
			default:
				s.Reason = stop(s.Reason) + " No version of it is live, so nothing serves now."
			}
			if x.Latest.Error == deploy.ImageMissing { // found now, whenever it was deployed
				s.at, s.Title = time.Time{}, "App is down"
			}
		case "live":
			s.state = fine
		case "building", "starting":
			s.state = unknown
		}
		out["deploy "+slot] = s

		if x.Type == store.TypeCron {
			s = sight{Alert: base, at: x.Run.At}
			s.Kind, s.Title, s.Path = KindCron, "Cron run failed", project+"/runs/"+x.Run.ID
			switch {
			case x.LiveID == "": // nothing runs it any more
			case x.Run.Status == store.RunFailed:
				s.state, s.Reason = bad, clean(x.Run.Error, maxReason)
			case x.Run.Status == store.RunSucceeded:
				s.state = fine
			default:
				s.state = unknown
			}
			out["cron "+slot] = s
			continue
		}
		if x.LiveID == "" {
			continue
		}
		key := "app " + slot
		s = sight{Alert: base, state: fine}
		s.Kind, s.Path = KindApp, project+"/deploys/"+x.LiveID
		trouble := m.Records.Trouble(x.LiveID)
		crashed := x.Restarts.Count > 0 && now.Sub(x.Restarts.At) < or(m.Calm, calm)
		nap := ""
		if trouble != nil || crashed || open[key] != "" {
			nap = m.Records.Resting(x.LiveID)
		}
		switch {
		case nap == proxy.NapFailed && trouble != nil:
			s.state, s.Title, s.Reason = bad, noWake, clean(trouble.Reason, maxReason)
		case nap == proxy.NapFailed, nap == proxy.NapWaking, nap != "" && open[key] == noWake:
			s.state = unknown // until it is up: a hanrel that started again only knows that it sleeps
		case nap != "":
			continue // asleep: off
		case crashed:
			s.state, s.Title, s.Reason, s.at, s.count = bad, "App crashed", clean(x.Restarts.Reason, maxReason), x.Restarts.At, x.Restarts.Count
		case trouble != nil:
			s.state, s.Title, s.Reason = bad, "App does not answer", clean(trouble.Reason, maxReason)
		}
		out[key] = s
	}

	databases, err := m.Store.DatabaseStates()
	if err != nil {
		return nil, err
	}
	for _, x := range databases {
		base := store.Alert{TeamID: x.TeamID, ProjectID: x.ProjectID, Subject: x.Project + " / " + x.Name, Path: "/projects/" + url.PathEscape(x.Project) + "/databases/" + url.PathEscape(x.Name)}
		s := sight{Alert: base, state: fine}
		s.Kind = KindDatabase
		switch {
		case x.Status == store.DBCreating, x.Status == store.DBRestoring:
			s.state = unknown
		case x.Status == store.DBFailed:
			s.state, s.Title, s.Reason = bad, "Database is down", clean(x.Error, maxReason)
		case x.Restarts.Count > 0 && now.Sub(x.Restarts.At) < or(m.Calm, calm):
			s.state, s.Title, s.Reason, s.at, s.count = bad, "Database crashed", clean(x.Restarts.Reason, maxReason), x.Restarts.At, x.Restarts.Count
		}
		out["database "+x.ID] = s

		s = sight{Alert: base, at: x.Backup.At}
		s.Kind, s.Title = KindBackup, "Backup failed"
		switch {
		case x.Backup.Status == store.BackupFailed:
			s.state, s.Reason = bad, clean(x.Backup.Error, maxReason)
		case x.Backup.Status == store.BackupRunning:
			s.state = unknown
		case x.Backup.Status != store.BackupDone: // none was taken
		case x.Copied, !x.Bucket && x.Backup.Error == "":
			s.state = fine
		case !x.Bucket: // the copy failed, and is wanted no more
		case x.Backup.Error != "":
			s.state, s.Title, s.Reason = bad, "Backup was not copied to the bucket", clean(x.Backup.Error, maxReason)
		default: // it is being copied
			s.state = unknown
		}
		out["backup "+x.ID] = s
	}

	if d, ok := m.Records.Disk(); ok {
		s := sight{Alert: store.Alert{TeamID: store.DefaultTeam, Kind: KindDisk, Title: "Server is low on disk space", Subject: "this server", Path: "/settings/box"}, state: fine}
		if d.Low {
			s.state, s.Reason = bad, clean(d.Detail, maxReason)
		}
		out["disk"] = s
	}
	return out, nil
}
