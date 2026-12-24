package deploy

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/blueprint"
	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// readTimeout bounds reading hanrel.yaml from the repo.
const readTimeout = 30 * time.Second

// readError is a failure to read or accept a commit's hanrel.yaml, with git's
// redacted output.
type readError struct {
	err error
	log string
}

func (e *readError) Error() string { return e.err.Error() }

// readBlueprint reads hanrel.yaml at ref (fetched from fetchRef when set) of
// p's repo and returns it, nil when there is none, with the commit it is
// from, which must be want unless that is "".
func (d *Deployer) readBlueprint(ctx context.Context, p store.Project, ref, fetchRef, want, dir string) (*blueprint.File, string, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	tok, err := "", error(nil)
	if dir == "" {
		if tok, err = d.token(ctx, p); err != nil {
			return nil, "", &readError{err: fmt.Errorf("github token: %w", err)}
		}
	}
	var vals [][]byte
	if tok != "" {
		vals = [][]byte{[]byte(tok), []byte(base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok)))}
	}
	var log bytes.Buffer
	data, commit, ok, err := d.Builder.ReadFile(ctx, build.Request{RepoURL: p.RepoURL, Ref: ref, FetchRef: fetchRef, GitToken: tok, WantCommit: want, Dir: dir, Log: &log}, blueprint.Name, blueprint.MaxSize)
	if err != nil {
		return nil, "", &readError{err: errors.New(redact("read "+blueprint.Name+": "+err.Error(), vals)), log: redact(log.String(), vals)}
	}
	if !ok {
		return nil, commit, nil
	}
	f, err := blueprint.Parse(data)
	if err != nil {
		return nil, commit, &readError{err: err}
	}
	return &f, commit, nil
}

// declared seals f's values for the store.
func (d *Deployer) declared(f *blueprint.File) ([]store.Declared, error) {
	seal := func(vals map[string]string) (map[string][]byte, error) {
		out := make(map[string][]byte, len(vals))
		for k, v := range vals {
			sealed, err := secrets.Seal(d.Key, []byte(v))
			if err != nil {
				return nil, fmt.Errorf("seal env %s: %w", k, err)
			}
			out[k] = sealed
		}
		return out, nil
	}
	var out []store.Declared
	for _, s := range f.Services {
		var syncKeys []string
		for _, e := range s.Env {
			if e.Sync != nil {
				syncKeys = append(syncKeys, e.Key)
			}
		}
		x := store.Declared{Sync: syncKeys, Name: s.Name, Type: s.Type, Config: s.ServiceConfig, Values: map[string]map[string][]byte{}, Defaults: map[string]map[string][]byte{}}
		for _, environment := range []string{store.EnvProduction, store.EnvPreview} {
			random := map[string]string{}
			for _, e := range s.Env {
				if e.Generate {
					b := make([]byte, 32)
					rand.Read(b)
					random[e.Key] = hex.EncodeToString(b)
				}
			}
			var err1, err2 error
			x.Values[environment], err1 = seal(s.Values(environment))
			x.Defaults[environment], err2 = seal(random)
			if err := errors.Join(err1, err2); err != nil {
				return nil, err
			}
		}
		x.Links, x.ServiceLinks = s.Links(), s.ServiceLinks()
		out = append(out, x)
	}
	return out, nil
}

// databases are f's databases for the store, each with a password in case it
// is new.
func (d *Deployer) databases(f *blueprint.File) ([]store.DeclaredDatabase, error) {
	var out []store.DeclaredDatabase
	for _, x := range f.Databases {
		pw, err := NewPassword(d.Key)
		if err != nil {
			return nil, err
		}
		out = append(out, store.DeclaredDatabase{Name: x.Name, Engine: x.Engine, Version: x.Version, Config: x.DatabaseChange, Password: pw})
	}
	return out, nil
}

// databaseLimits are the limits a database has now, none if there is no such.
func (d *Deployer) databaseLimits(projectID, name string) store.ServiceConfig {
	db, err := d.Store.GetDatabase(projectID, name)
	if err != nil {
		return store.ServiceConfig{}
	}
	return store.ServiceConfig{CPUMillis: db.Config.CPUMillis, MemoryMB: db.Config.MemoryMB, PIDs: db.Config.PIDs}
}

// refused records a deploy of svc that failed before it could start, so a
// broken hanrel.yaml shows up where every other failure does. Pass it on like
// any deploy: Execute reports its error.
func (d *Deployer) refused(svc store.Service, previewID, ref, commit string, why error) ([]store.Deploy, error) {
	dep, err := d.Store.CreateDeploy(store.Deploy{ProjectID: svc.ProjectID, ServiceID: svc.ID, Config: svc.Config, PreviewID: previewID, Ref: ref, Commit: commit, Status: "failed", Error: why.Error()})
	if err != nil {
		return nil, err
	}
	if err := createBuildLog(d.DataDir, dep.ID); err != nil {
		return nil, err
	}
	var re *readError
	if errors.As(why, &re) && re.log != "" {
		if err := appendLog(BuildLogPath(d.DataDir, dep.ID), re.log); err != nil {
			return nil, err
		}
	}
	return []store.Deploy{dep}, nil
}

// others are the services a push deploys besides the ones hanrel.yaml
// declares: those made through the API, but not a primary service that never
// deployed (every project starts with one, wanted or not).
func (d *Deployer) others(projectID string) ([]store.Service, error) {
	svcs, err := d.Store.ListServices(projectID)
	if err != nil {
		return nil, err
	}
	var out []store.Service
	for _, svc := range svcs {
		if svc.ManagedBy != "" {
			continue
		}
		if svc.Primary {
			if used, err := d.Store.EverDeployed(svc.ID); err != nil {
				return nil, err
			} else if !used {
				continue
			}
		}
		out = append(out, svc)
	}
	return out, nil
}

// Release is what one commit does to a project's production.
type Release struct {
	Deploys []store.Deploy
	// Left are the services the commit's hanrel.yaml stopped declaring. They
	// are not deployed: they run on as they are, editable from now on.
	Left []string
}

// maxPIDs is the most processes a hanrel.yaml can allow one service.
const maxPIDs = 8192

// overBox names the limit of c no hanrel.yaml may set on this box, "" for none:
// more than every CPU, three quarters of the memory, or maxPIDs. What the
// service already has, set through the API, is always allowed.
func (d *Deployer) overBox(c, has store.ServiceConfig) string {
	cpu, mem := d.Runner.Capacity()
	for _, l := range []struct {
		name           string
		want, has, box int64
	}{{"cpuMillis", c.CPUMillis, has.CPUMillis, cpu}, {"memoryMB", c.MemoryMB, has.MemoryMB, mem * 3 / 4}, {"pids", c.PIDs, has.PIDs, maxPIDs}} {
		if l.want > l.box && l.want > l.has {
			return fmt.Sprintf("%s: %d is more than this box allows (%d)", l.name, l.want, l.box)
		}
	}
	return ""
}

// PrepareRelease applies hanrel.yaml, if ref has one, to projectID's services
// and records a building production deploy of ref for each of them that due
// accepts (nil accepts all). commit, when known, must be what ref is. The
// caller passes every deploy to Execute. A file that cannot be read or
// applied changes nothing and yields one failed deploy, of the primary
// service.
func (d *Deployer) PrepareRelease(ctx context.Context, projectID, ref, commit string, due func(store.Service) (bool, error)) (Release, error) {
	var out Release
	if err := validate.Ref(ref); err != nil {
		return out, err
	}
	p, err := d.Store.ProjectByID(projectID)
	if err != nil {
		return out, err
	}
	// Two releases of a project never interleave their files.
	defer d.lock("release/" + p.ID)()
	if err := d.CheckDomains(ctx, p); err != nil {
		return out, err
	}
	primary, err := d.Store.PrimaryService(p.ID)
	if err != nil {
		return out, err
	}
	refuse := func(commit string, why error) (Release, error) {
		deps, err := d.refused(primary, "", ref, commit, why)
		return Release{Deploys: deps}, err
	}
	f, got, err := d.readBlueprint(ctx, p, ref, "", commit, "")
	if err != nil {
		return refuse(commit, err)
	}
	if p.GitHubRepoID != 0 {
		ref = got // GitHub serves any commit, so a branch that moves on cannot fail the builds
	}
	before, err := d.Store.ListServices(p.ID)
	if err != nil {
		return out, err
	}
	var svcs []store.Service
	need := map[string][]string{} // by service ID, the sync: false keys production must have
	by := startedBy(ctx)
	entry := store.AuditEntry{TeamID: p.TeamID, Actor: by.Actor, IP: by.IP, Action: "blueprint:apply", Target: p.Name + " commit=" + got}
	if f == nil {
		if slices.ContainsFunc(before, func(s store.Service) bool { return s.ManagedBy == store.ManagedBlueprint }) {
			if _, out.Left, err = d.Store.ApplyBlueprint(p.ID, got, nil, &entry); err != nil {
				return out, err
			}
			if before, err = d.Store.ListServices(p.ID); err != nil {
				return out, err
			}
		}
		svcs = before
	} else {
		for _, s := range f.Services {
			var has store.ServiceConfig
			if i := slices.IndexFunc(before, func(b store.Service) bool { return b.Name == s.Name && b.Type == s.Type }); i >= 0 {
				has = before[i].Config
			}
			if why := d.overBox(s.ServiceConfig, has); why != "" {
				return refuse(got, fmt.Errorf("%s: service %s: %s", blueprint.Name, s.Name, why))
			}
		}
		decl, err := d.declared(f)
		if err != nil {
			return out, err
		}
		for _, x := range f.Databases {
			c := x.On(store.DatabaseConfig{})
			if why := d.overBox(store.ServiceConfig{CPUMillis: c.CPUMillis, MemoryMB: c.MemoryMB, PIDs: c.PIDs}, d.databaseLimits(p.ID, x.Name)); why != "" {
				return refuse(got, fmt.Errorf("%s: database %s: %s", blueprint.Name, x.Name, why))
			}
		}
		dbs, err := d.databases(f)
		if err != nil {
			return out, err
		}
		if svcs, out.Left, err = d.Store.ApplyBlueprint(p.ID, got, decl, &entry, dbs...); errors.Is(err, store.ErrAudit) {
			return out, err // nothing is wrong with the file
		} else if err != nil {
			return refuse(got, fmt.Errorf("%s: %w", blueprint.Name, err))
		}
		if d.Data != nil {
			if err := d.Data.BringUp(p.ID); err != nil {
				return out, err
			}
		}
		for i, s := range f.Services {
			for _, e := range s.Env {
				if e.Sync != nil && !e.PreviewOnly {
					need[svcs[i].ID] = append(need[svcs[i].ID], e.Key)
				}
			}
		}
		rest, err := d.others(p.ID)
		if err != nil {
			return out, err
		}
		svcs = append(svcs, rest...)
	}
	defer d.lock(domainsKey(p))()
	for _, svc := range svcs {
		if svc.LeftBlueprint == got {
			continue // this commit is the one that let go of it
		}
		if due != nil {
			if ok, err := due(svc); err != nil {
				return out, err
			} else if !ok {
				continue
			}
		}
		deps, err := d.prepareNeeding(svc, ref, got, need[svc.ID])
		if err != nil {
			return out, fmt.Errorf("service %s: %w", svc.Name, err)
		}
		out.Deploys = append(out.Deploys, deps...)
	}
	return out, nil
}

// prepareNeeding is PrepareService at commit, refused while a key the file
// marks sync: false has no production value.
func (d *Deployer) prepareNeeding(svc store.Service, ref, commit string, keys []string) ([]store.Deploy, error) {
	env, err := d.Store.Env(svc.ID, store.EnvProduction)
	if err != nil {
		return nil, err
	}
	keys = slices.DeleteFunc(keys, func(k string) bool { _, ok := env[k]; return ok })
	if len(keys) > 0 {
		return d.refused(svc, "", ref, commit, fmt.Errorf("%s: service %s needs a value for %s: set it with hanrel env set --service %s", blueprint.Name, svc.Name, strings.Join(keys, ", "), svc.Name))
	}
	dep, err := d.prepare(svc, ref, commit)
	return []store.Deploy{dep}, err
}

// previewExtra is what a branch's hanrel.yaml adds to one service of its
// preview.
type previewExtra struct {
	values   map[string][]byte // sealed, in the repo
	generate []string          // keys to make up a value for
	links    []store.Link      // to databases of the project's or of this file
	// addresses are its links to services of this file.
	addresses []addressLink
	note      string // for the build log
}

// linked reports whether the file takes key from a database or a service.
func (x *previewExtra) linked(key string) bool {
	return slices.ContainsFunc(x.links, func(l store.Link) bool { return l.Key == key }) ||
		slices.ContainsFunc(x.addresses, func(l addressLink) bool { return l.key == key })
}

// previewSecret is the generated value of key for a service of one preview:
// the same on every push, different in every preview, and stored nowhere, so a
// branch leaves nothing behind.
func (d *Deployer) previewSecret(previewID, service, key string) string {
	m := hmac.New(sha256.New, subkey(d.Key, "hanrel preview generated env v1"))
	_, _ = io.WriteString(m, previewID+"\x00"+service+"\x00"+key) // hash writes never fail
	return hex.EncodeToString(m.Sum(nil))
}

// capToProduction lowers the limits a branch asks for to what the same service
// has in production, or to the defaults if it has none there, and says so.
// Raising them takes the API, or the file on the production branch.
func capToProduction(c store.ServiceConfig, has store.ServiceConfig) (store.ServiceConfig, string) {
	timeout, drain := int64(c.TimeoutSeconds), int64(c.DrainSeconds)
	var notes []string
	for _, l := range []struct {
		name      string
		want      *int64
		has, dflt int64
	}{
		{"cpuMillis", &c.CPUMillis, has.CPUMillis, runtime.DefaultLimits.NanoCPUs / 1e6},
		{"memoryMB", &c.MemoryMB, has.MemoryMB, runtime.DefaultLimits.MemoryBytes >> 20},
		{"pids", &c.PIDs, has.PIDs, runtime.DefaultLimits.PIDs},
		{"timeoutSeconds", &timeout, int64(has.TimeoutSeconds), int64(defaultRunTimeout / time.Second)},
		{"drainSeconds", &drain, int64(has.DrainSeconds), int64(defaultDrain / time.Second)},
	} {
		limit, want := cmp.Or(l.has, l.dflt), cmp.Or(*l.want, l.dflt)
		if want > limit {
			*l.want = limit
			notes = append(notes, fmt.Sprintf("%s %d", l.name, limit))
		}
	}
	c.TimeoutSeconds, c.DrainSeconds = int(timeout), int(drain)
	if len(notes) == 0 {
		return c, ""
	}
	return c, "hanrel: a preview gets at most production's limits: " + strings.Join(notes, ", ") + "\n"
}

// maxPreviewServices is how many services a branch's file may declare: as many
// as the project has and five more, and at least ten.
func maxPreviewServices(own int) int { return max(10, own+5) }

// branchDatabase is the database a branch's file calls name: production's, or
// one without an ID if production has none: like any other it goes to the
// preview, and the branch makes nothing for production. What merging
// the file would refuse is refused here.
func (d *Deployer) branchDatabase(projectID string, f *blueprint.File, name string, own []store.Service) (store.Database, error) {
	x := f.Databases[slices.IndexFunc(f.Databases, func(x blueprint.Database) bool { return x.Name == name })] // Parse checked it is there
	db, err := d.Store.GetDatabase(projectID, name)
	if err == nil {
		if db.Engine != x.Engine || (x.Version != "" && db.Version != x.Version) {
			return db, fmt.Errorf("%w: it runs as %s %s, which a file cannot change; use another name", validate.ErrInvalid, db.Engine, db.Version)
		}
		return db, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return db, err
	}
	if slices.ContainsFunc(own, func(s store.Service) bool { return s.Name == name }) {
		return db, fmt.Errorf("%w: the project has a service of that name", validate.ErrInvalid)
	}
	return store.Database{ProjectID: projectID, Name: name, Engine: x.Engine, Version: x.Version}, nil
}

// previewServices returns the services pv runs at commit, with what the
// commit's hanrel.yaml adds to each, by service ID. The file is this preview's
// alone: nothing of it reaches production. A fork's file is not read: its
// author does not get to add services or raise limits. A nil service list
// comes with a refused deploy to report instead.
func (d *Deployer) previewServices(ctx context.Context, p store.Project, pv store.Preview, ref, fetchRef, commit, dir string) ([]store.Service, map[string]*previewExtra, []store.Deploy, error) {
	refuse := func(why error) ([]store.Service, map[string]*previewExtra, []store.Deploy, error) {
		primary, err := d.Store.PrimaryService(p.ID)
		if err != nil {
			return nil, nil, nil, err
		}
		deps, err := d.refused(primary, pv.ID, ref, commit, why)
		return nil, nil, deps, err
	}
	own, err := d.Store.ListServices(p.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	var f *blueprint.File
	if !pv.Fork {
		if f, _, err = d.readBlueprint(ctx, p, ref, fetchRef, commit, dir); err != nil {
			return refuse(err)
		}
	}
	if f == nil {
		return own, nil, nil, nil
	}
	if n := maxPreviewServices(len(own)); len(f.Services) > n {
		return refuse(fmt.Errorf("%s: a preview of this project has at most %d services", blueprint.Name, n))
	}
	decl, err := d.declared(f)
	if err != nil {
		return nil, nil, nil, err
	}
	svcs, err := d.Store.PreviewServices(pv, decl)
	if err != nil {
		return refuse(fmt.Errorf("%s: %w", blueprint.Name, err))
	}
	extra := map[string]*previewExtra{}
	for i, svc := range svcs {
		x := &previewExtra{values: decl[i].Values[store.EnvPreview], generate: slices.Sorted(maps.Keys(decl[i].Defaults[store.EnvPreview]))}
		for _, key := range slices.Sorted(maps.Keys(decl[i].Links)) {
			l := decl[i].Links[key]
			db, err := d.branchDatabase(p.ID, f, l.Database, own)
			if errors.Is(err, validate.ErrInvalid) {
				return refuse(fmt.Errorf("%s: database %s: %w", blueprint.Name, l.Database, err))
			}
			if err != nil {
				return nil, nil, nil, err
			}
			x.links = append(x.links, store.Link{Key: key, Property: l.Property, Database: db, Managed: true})
		}
		for _, key := range slices.Sorted(maps.Keys(decl[i].ServiceLinks)) {
			l := decl[i].ServiceLinks[key]
			// Parse checked it is there. svcs is in the file's order; the primary
			// can have another name than the file's.
			j := slices.IndexFunc(decl, func(o store.Declared) bool { return o.Name == l.Service })
			x.addresses = append(x.addresses, addressLink{key, l.Property, svcs[j]})
		}
		var has store.ServiceConfig
		if j := slices.IndexFunc(own, func(o store.Service) bool { return o.ID == svc.ID }); j >= 0 {
			has = own[j].Config
		}
		svcs[i].Config, x.note = capToProduction(svc.Config, has)
		extra[svc.ID] = x
	}
	rest, err := d.others(p.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, svc := range rest {
		// One the file declares as something else is not in this preview.
		if !slices.ContainsFunc(svcs, func(s store.Service) bool { return s.ID == svc.ID || s.Name == svc.Name }) {
			svcs = append(svcs, svc)
		}
	}
	return svcs, extra, nil, nil
}
