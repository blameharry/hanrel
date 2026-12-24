package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
)

// errNoAddress means a service link leads nowhere, in words for the project's
// team.
var errNoAddress = errors.New("service address")

// addressLink is an env var that gets a property of target's address. A target
// without an ID, only a name, is not part of the preview.
type addressLink struct {
	key, property string
	target        store.Service
}

// address is property of the address s has for as long as it exists: the host
// its deploys are routed on, never a per-push one, so it is known before s is
// ever deployed. In production a custom domain that points here takes the place of the
// primary service's host: it is the origin visitors' browsers send.
func (d *Deployer) address(s slot, property string) (string, error) {
	if err := store.CheckAddress(s.svc.Type, property); err != nil {
		return "", err
	}
	if !store.Public(s.svc.Type) {
		port := strconv.Itoa(s.svc.Config.Port)
		switch property {
		case "port":
			return port, nil
		case "hostport":
			return s.svc.Name + ":" + port, nil
		}
		return s.svc.Name, nil
	}
	hosts := d.hosts(s, store.Deploy{})
	if len(hosts) == 0 {
		return "", errors.New("its name is too long for a preview host")
	}
	host := hosts[0]
	if s.pv.ID == "" && s.svc.Primary {
		custom, err := d.customDomain(s.p.ID)
		if err != nil {
			return "", err
		}
		host = cmp.Or(custom, host)
	}
	if property == "host" {
		return host, nil
	}
	if d.AppURL != nil {
		return d.AppURL(host), nil
	}
	return "https://" + host, nil
}

// customDomain is the custom domain a project goes by, "" without one: the
// shortest of those that are verified and, as CheckDomains last found, point
// here, then the first by name.
func (d *Deployer) customDomain(projectID string) (string, error) {
	all, err := d.Store.ListDomains(projectID)
	if err != nil {
		return "", err
	}
	all = slices.DeleteFunc(all, func(x store.Domain) bool { return x.VerifiedAt.IsZero() || !x.Reaches })
	if len(all) == 0 {
		return "", nil
	}
	return slices.MinFunc(all, func(a, b store.Domain) int {
		return cmp.Or(cmp.Compare(len(a.Host), len(b.Host)), cmp.Compare(a.Host, b.Host))
	}).Host, nil
}

// CheckDomains asks DNS once where the project's custom domains point and
// remembers the definite answers; one that failed changes nothing. Every address
// is worked out from what is remembered. PrepareRelease does it for a release;
// call it before PrepareService and PrepareUpload.
func (d *Deployer) CheckDomains(ctx context.Context, p store.Project) error {
	if d.PointHere == nil {
		return nil
	}
	here, err := d.PointHere(ctx, p)
	if err := errors.Join(err, ctx.Err()); err != nil {
		return fmt.Errorf("custom domains: %w", err)
	}
	defer d.lock(domainsKey(p))() // not in the middle of a release
	return d.Store.SetDomainsReach(p.ID, here)
}

// domainsKey locks what CheckDomains remembers of p, so that all services of one
// release get the same addresses.
func domainsKey(p store.Project) string { return "domains/" + p.ID }

// addAddresses puts links and what s is told about itself into env, sealed. A
// key env has already keeps its value. It returns the keys it set: none is a
// secret, and all stay out of log redaction.
func (d *Deployer) addAddresses(s slot, links []addressLink, env map[string][]byte) (public []string, err error) {
	set := func(key, value string) error {
		if _, ok := env[key]; ok {
			return nil
		}
		public = append(public, key)
		env[key], err = secrets.Seal(d.Key, []byte(value))
		return err
	}
	for _, l := range links {
		if _, ok := env[l.key]; ok {
			continue
		}
		if l.target.ID == "" {
			return nil, fmt.Errorf("%w: %s comes from service %s, which this preview does not run; production's address is never used instead. Set a value for previews (hanrel env set --preview), or have the branch's hanrel.yaml declare %s", errNoAddress, l.key, l.target.Name, l.target.Name)
		}
		v, err := d.address(slot{p: s.p, svc: l.target, pv: s.pv}, l.property)
		if err != nil {
			return nil, fmt.Errorf("%w: %s comes from service %s: %w", errNoAddress, l.key, l.target.Name, err)
		}
		if err := set(l.key, v); err != nil {
			return nil, err
		}
	}
	name := store.EnvProduction
	if s.pv.ID != "" {
		name = store.EnvPreview
	}
	if err := set(store.EnvSelfName, name); err != nil {
		return nil, err
	}
	if store.Public(s.svc.Type) {
		own, err := d.address(s, "url")
		if err != nil {
			return nil, err
		}
		if err := set(store.EnvSelfURL, own); err != nil {
			return nil, err
		}
	}
	return public, nil
}

// addressLinks are svc's links in production.
func (d *Deployer) addressLinks(serviceID string) ([]addressLink, error) {
	links, err := d.Store.ServiceAddresses(serviceID)
	if err != nil {
		return nil, fmt.Errorf("read service links: %w", err)
	}
	var out []addressLink
	for _, l := range links {
		out = append(out, addressLink{l.Key, l.Property, l.Service})
	}
	return out, nil
}

// previewAddressLinks are svc's links in a preview that runs svcs: those of its
// commit's hanrel.yaml (extra, nil without one) and those made through the API,
// each leading to the service of svcs that stands for its target.
func (d *Deployer) previewAddressLinks(svc store.Service, svcs []store.Service, extra *previewExtra) ([]addressLink, error) {
	links, err := d.Store.ServiceAddresses(svc.ID)
	if err != nil {
		return nil, fmt.Errorf("read service links: %w", err)
	}
	var out []addressLink
	if extra != nil {
		out = slices.Clone(extra.addresses)
	}
	for _, l := range links {
		if extra != nil && (l.Managed || extra.linked(l.Key)) {
			continue // this commit's file says it instead of production's
		}
		// By ID first: a branch's file can give the primary another name. By name
		// for one the branch gives another type.
		i := slices.IndexFunc(svcs, func(x store.Service) bool { return x.ID == l.Service.ID })
		if i < 0 {
			i = slices.IndexFunc(svcs, func(x store.Service) bool { return x.Name == l.Service.Name })
		}
		target := store.Service{Name: l.Service.Name}
		if i >= 0 {
			target = svcs[i]
		}
		out = append(out, addressLink{l.Key, l.Property, target}) // after extra's, which win
	}
	return out, nil
}
