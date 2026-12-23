package deploy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/blueprint"
	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// readTimeout bounds reading hanrel.yaml from the repo.
const readTimeout = time.Minute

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
func (d *Deployer) readBlueprint(ctx context.Context, p store.Project, ref, fetchRef, want string) (*blueprint.File, string, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	tok, err := d.token(ctx, p)
	if err != nil {
		return nil, "", &readError{err: fmt.Errorf("github token: %w", err)}
	}
	var vals [][]byte
	if tok != "" {
		vals = [][]byte{[]byte(tok), []byte(base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok)))}
	}
	var log bytes.Buffer
	data, commit, ok, err := d.Builder.ReadFile(ctx, build.Request{RepoURL: p.RepoURL, Ref: ref, FetchRef: fetchRef, GitToken: tok, WantCommit: want, Log: &log}, blueprint.Name, blueprint.MaxSize)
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
		x := store.Declared{Name: s.Name, Type: s.Type, Config: s.ServiceConfig, Values: map[string]map[string][]byte{}, Defaults: map[string]map[string][]byte{}}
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
		out = append(out, x)
	}
	return out, nil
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
		if err := os.WriteFile(BuildLogPath(d.DataDir, dep.ID), []byte(re.log), 0o600); err != nil { // exists already with 0600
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
			deps, err := d.Store.ListServiceDeploys(svc.ID, "")
			if err != nil {
				return nil, err
			}
			if len(deps) == 0 {
				continue
			}
		}
		out = append(out, svc)
	}
	return out, nil
}

// PrepareRelease applies hanrel.yaml, if ref has one, to projectID's services
// and records a building production deploy of ref for each of them that due
// accepts (nil accepts all). commit, when known, must be what ref is. The
// caller passes every deploy to Execute. A file that cannot be read or
// applied changes nothing and yields one failed deploy, of the primary
// service.
func (d *Deployer) PrepareRelease(ctx context.Context, projectID, ref, commit string, due func(store.Service) (bool, error)) ([]store.Deploy, error) {
	if err := validate.Ref(ref); err != nil {
		return nil, err
	}
	p, err := d.Store.ProjectByID(projectID)
	if err != nil {
		return nil, err
	}
	// Two releases of a project never interleave their files.
	defer d.lock("release/" + p.ID)()
	primary, err := d.Store.PrimaryService(p.ID)
	if err != nil {
		return nil, err
	}
	f, got, err := d.readBlueprint(ctx, p, ref, "", commit)
	if err != nil {
		return d.refused(primary, "", ref, commit, err)
	}
	if p.GitHubRepoID != 0 {
		ref = got // GitHub serves any commit, so a branch that moves on cannot fail the builds
	}
	var svcs []store.Service
	need := map[string][]string{} // by service ID, the sync: false keys
	if f == nil {
		all, err := d.Store.ListServices(p.ID)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(all, func(s store.Service) bool { return s.ManagedBy == store.ManagedBlueprint }) {
			// The file is gone: its services stay, editable again.
			if _, err := d.Store.ApplyBlueprint(p.ID, nil); err != nil {
				return nil, err
			}
			if all, err = d.Store.ListServices(p.ID); err != nil {
				return nil, err
			}
		}
		svcs = slices.DeleteFunc(all, func(s store.Service) bool { return s.ManagedBy == store.ManagedPreview })
	} else {
		decl, err := d.declared(f)
		if err != nil {
			return nil, err
		}
		if svcs, err = d.Store.ApplyBlueprint(p.ID, decl); err != nil {
			return d.refused(primary, "", ref, got, fmt.Errorf("%s: %w", blueprint.Name, err))
		}
		if err := d.Store.Audit(store.AuditEntry{TeamID: p.TeamID, Actor: "hanrel", Action: "blueprint:apply", Target: p.Name + " commit=" + got}); err != nil {
			return nil, err
		}
		for i, s := range f.Services {
			for _, e := range s.Env {
				if e.Sync != nil {
					need[svcs[i].ID] = append(need[svcs[i].ID], e.Key)
				}
			}
		}
		rest, err := d.others(p.ID)
		if err != nil {
			return nil, err
		}
		svcs = append(svcs, rest...)
	}
	var out []store.Deploy
	for _, svc := range svcs {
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
		out = append(out, deps...)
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

// previewServices returns the services pv runs at commit, with the values
// the commit's hanrel.yaml sets by service ID. A fork's file is not read: its
// author does not get to add services or raise limits. A nil service list
// comes with a refused deploy to report instead.
func (d *Deployer) previewServices(ctx context.Context, p store.Project, pv store.Preview, ref, fetchRef, commit string) ([]store.Service, map[string]map[string][]byte, []store.Deploy, error) {
	refuse := func(why error) ([]store.Service, map[string]map[string][]byte, []store.Deploy, error) {
		primary, err := d.Store.PrimaryService(p.ID)
		if err != nil {
			return nil, nil, nil, err
		}
		deps, err := d.refused(primary, pv.ID, ref, commit, why)
		return nil, nil, deps, err
	}
	var f *blueprint.File
	if !pv.Fork {
		var err error
		if f, _, err = d.readBlueprint(ctx, p, ref, fetchRef, commit); err != nil {
			return refuse(err)
		}
	}
	if f == nil {
		svcs, err := d.Store.ListServices(p.ID)
		return slices.DeleteFunc(svcs, func(s store.Service) bool { return s.ManagedBy == store.ManagedPreview }), nil, nil, err
	}
	decl, err := d.declared(f)
	if err != nil {
		return nil, nil, nil, err
	}
	svcs, err := d.Store.PreviewServices(p.ID, decl)
	if err != nil {
		return refuse(fmt.Errorf("%s: %w", blueprint.Name, err))
	}
	values := map[string]map[string][]byte{}
	for i, svc := range svcs {
		values[svc.ID] = decl[i].Values[store.EnvPreview]
	}
	rest, err := d.others(p.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, svc := range rest {
		if !slices.ContainsFunc(svcs, func(s store.Service) bool { return s.ID == svc.ID }) {
			svcs = append(svcs, svc)
		}
	}
	return svcs, values, nil, nil
}
