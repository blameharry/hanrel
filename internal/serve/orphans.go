package serve

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/blameharry/hanrel/internal/api"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

// A hanrel.db that was put back (by an admin, or by the revert of an update) is
// older than what runs: containers of deploys, runs and databases it does not
// know go on running, on the networks of projects it may know. They go before
// anything is started or routed. A database can only be older than the box,
// never newer: every copy was taken in the past, hanrel update refuses to
// downgrade, and rows without a container are what Restore starts anyway.

// InstallID says which hanrel a container belongs to. It comes from the master
// key, which is not in the database: a restored hanrel.db keeps it, another
// data directory has another.
func InstallID(key []byte) (string, error) {
	b, err := hkdf.Key(sha256.New, key, nil, "hanrel install id v1", 16)
	return hex.EncodeToString(b), err
}

// containers is what evictOrphans needs of *runtime.Runtime.
type containers interface {
	Containers(ctx context.Context) ([]runtime.Found, error)
	Evict(ctx context.Context, f runtime.Found) error
}

type orphanOptions struct {
	install, dataDir string
	// dedicated: the daemon is this hanrel's alone, as on an installed box. On a
	// dev Mac and in CI several share one.
	dedicated bool
	// all removes every container the database does not know, whosever it is.
	all bool
}

// evictOrphans stops and removes the containers st does not know, and keeps
// their volumes. It touches nothing and fails if st may be the wrong database
// for this box: then those containers may be everybody's apps.
func evictOrphans(ctx context.Context, st *store.Store, rt containers, o orphanOptions) error {
	found, err := rt.Containers(ctx)
	if err != nil {
		return err
	}
	var known, ours, unlabelled, foreign, evict []runtime.Found
	for _, c := range found {
		if r := c.Labels["hanrel.role"]; r == "once" || r == "helper" || c.Labels["hanrel.builder"] == "fork" {
			continue // short lived, on no app's network; forks' are removed next (Builders.Cleanup)
		}
		ok, err := st.Owned(c.Name)
		if err != nil {
			return err
		}
		if ok && c.Labels["hanrel.builder"] != "" {
			continue // says nothing: every database has the default team
		}
		if ok {
			known = append(known, c)
			if stale, err := adopt(st, c); err != nil {
				return err
			} else if stale {
				evict = append(evict, c)
			}
			continue
		}
		switch c.Labels[runtime.InstallLabel] {
		case o.install:
			ours = append(ours, c)
		case "":
			unlabelled = append(unlabelled, c)
		default:
			foreign = append(foreign, c)
		}
	}
	had, err := st.HadProjects()
	if err != nil {
		return err
	}
	wrong := slices.Concat(unlabelled, foreign)
	switch {
	case o.all:
		evict = slices.Concat(evict, ours, wrong)
		wrong = nil
	case len(ours) > 0 && !had:
		return refuseOrphans(o.dataDir, "never had a project", ours)
	case o.dedicated && len(wrong) > 0 && len(known)+len(ours) == 0:
		return refuseOrphans(o.dataDir, "knows none of them", wrong)
	default:
		evict = append(evict, ours...)
		if o.dedicated && len(known) > 0 { // from before containers carried the label
			evict, wrong = append(evict, unlabelled...), foreign
		}
	}
	if o.all {
		slog.Warn("--remove-unknown-containers is on: the check for a wrong hanrel.db is off. Take it out again once hanrel has started")
	}
	if len(wrong) > 0 {
		slog.Warn("containers of another hanrel are on this Docker daemon; they are left alone. If they are not wanted, start hanrel serve once with --remove-unknown-containers", "containers", names(wrong))
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8) // each may take its whole stop grace
	for _, c := range evict {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			if err := rt.Evict(ctx, c); err != nil {
				slog.Error("a container the database does not know could not be removed", "container", c.Name, "err", err)
				return
			}
			slog.Warn("removed a container the database does not know, as after hanrel.db was restored; its volumes are kept", "container", c.Name, "networks", c.Networks, "volumes", c.Volumes)
		})
	}
	wg.Wait()
	return ctx.Err()
}

// adopt settles a container of a deploy st knows. The row can be older than it:
// one whose deploy is live is the app itself, whichever container the row names,
// and gets into the row. Any other is to go, but for what Restore stops.
func adopt(st *store.Store, c runtime.Found) (evict bool, err error) {
	id := c.Labels["hanrel.deploy"]
	if id == "" || c.Labels["hanrel.run"] != "" { // Restore stops an interrupted run
		return false, nil
	}
	dep, err := st.GetDeploy(id)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch {
	case strings.HasSuffix(c.Name, "-seed"), dep.Status == "building", dep.Status == "starting":
		return true, nil // cut off, or live since: its volumes are kept either way
	case dep.ContainerID == c.ID:
		return false, nil
	case dep.Status == "live":
		slog.Info("found the container of a live deploy that hanrel.db names another for", "container", c.Name)
		return false, st.SetContainer(dep.ID, c.ID, "") // Restore reads its address
	}
	return true, nil
}

func names(cs []runtime.Found) string {
	const most = 5
	var out []string
	for _, c := range cs[:min(len(cs), most)] {
		out = append(out, c.Name)
	}
	s := strings.Join(out, ", ")
	if len(cs) > most {
		s += fmt.Sprintf(" and %d more", len(cs)-most)
	}
	return s
}

func refuseOrphans(dataDir, why string, cs []runtime.Found) error {
	return fmt.Errorf("this server has %d hanrel containers (%s), and the database in %s %s: it is empty or belongs to another hanrel. Nothing was stopped. "+
		"Check --data, or put the right hanrel.db and master.key back. To go on with this database, and stop and remove those containers (their volumes stay), start hanrel serve once with --remove-unknown-containers",
		len(cs), names(cs), dataDir, why)
}

// volumes is what leftovers needs of *runtime.Runtime.
type volumes interface {
	Containers(ctx context.Context) ([]runtime.Found, error)
	VolumeNames(ctx context.Context) ([]string, error)
	VolumeInfos(ctx context.Context) (map[string]runtime.VolumeInfo, error)
}

// scratchOf is the container a scratch volume was made for.
var scratchOf = regexp.MustCompile(`^(.+)-v[0-9]+$`)

// leftovers lists the volumes hanrel keeps though nothing uses them: their owner
// is not in st, or is a closed preview, or a deploy a restart cut off. hanrel
// never removes one: it may be the only copy of somebody's data.
func leftovers(ctx context.Context, st *store.Store, rt volumes, install string) ([]api.Leftover, error) {
	all, err := rt.VolumeNames(ctx)
	if err != nil {
		return nil, err
	}
	found, err := rt.Containers(ctx)
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	for _, c := range found {
		used[c.Name] = true
	}
	out := []api.Leftover{}
	var unknown []string
	for _, n := range all {
		ok, err := st.Owned(n)
		if err != nil {
			return nil, err
		}
		if ok {
			// Known, and in nothing's way, but nothing will ever remove it either.
			closed, cerr := st.Closed(n)
			spent := true
			if m := scratchOf.FindStringSubmatch(n); m != nil && !used[m[1]] {
				spent, err = st.Spent(m[1])
			}
			if err := errors.Join(cerr, err); err != nil {
				return nil, err
			}
			ok = !closed && spent
		}
		if !ok {
			unknown = append(unknown, n)
		}
	}
	if len(unknown) == 0 {
		return out, nil // sizes are slow to get
	}
	infos, err := rt.VolumeInfos(ctx)
	if err != nil {
		return nil, err
	}
	slices.Sort(unknown)
	for _, n := range unknown {
		i, ok := infos[n]
		if !ok || (i.Install != "" && i.Install != install) {
			continue // gone meanwhile, or another hanrel's
		}
		l := api.Leftover{Volume: n, Project: i.Project, CreatedAt: i.CreatedAt}
		if i.Size >= 0 {
			l.SizeBytes = &i.Size
		}
		out = append(out, l)
	}
	return out, nil
}

// logLeftovers logs them once, at startup.
func logLeftovers(ctx context.Context, list func(context.Context) ([]api.Leftover, error)) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	ls, err := list(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("look for volumes the database does not know", "err", err)
		}
		return
	}
	for _, l := range ls {
		size := "unknown"
		if l.SizeBytes != nil {
			size = fmt.Sprintf("%.1f MiB", float64(*l.SizeBytes)/(1<<20))
		}
		slog.Warn("a volume the database does not know is kept (hanrel leftovers lists them)", "volume", l.Volume, "project", l.Project, "size", size)
	}
}
