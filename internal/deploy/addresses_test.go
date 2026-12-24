package deploy

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/store"
)

const siteAndAPI = `
services:
  - name: web
    type: static
    env: [{key: VITE_API_URL, fromService: {name: api}}, {key: STORE_HOST, fromService: {name: store, property: host}}]
  - name: api
    type: web
    env:
      - {key: WEB_ORIGIN, fromService: {name: web}}
      - {key: STORE, fromService: {name: store, property: hostport}}
      - {key: STORE_PORT, fromService: {name: store, property: port}}
  - {name: store, type: private, port: 4000}
`

// opened is the env a deploy runs with.
func (e env) opened(t *testing.T, dep store.Deploy) map[string]string {
	t.Helper()
	out, err := e.d.open(dep.Env)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// previewAll deploys pd and returns its deploys by service name.
func (e env) previewAll(t *testing.T, pd PreviewDeploy) map[string]store.Deploy {
	t.Helper()
	deps, err := e.d.PreparePreview(context.Background(), e.p.ID, pd)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]store.Deploy{}
	for _, dep := range deps {
		if dep, err = e.d.Execute(context.Background(), dep); err != nil {
			t.Fatal(err)
		}
		svc, err := e.d.Store.DeployService(dep)
		if err != nil {
			t.Fatal(err)
		}
		out[svc.Name] = dep
	}
	return out
}

func (e env) actor(t *testing.T) store.Actor {
	t.Helper()
	_, tok, err := e.d.Store.CreateToken(store.Token{TeamID: e.p.TeamID})
	if err != nil {
		t.Fatal(err)
	}
	return store.Actor{TokenID: tok.ID, TeamID: tok.TeamID, Role: store.RoleOwner}
}

// A site and an API that point at each other each know the other's address
// before either was deployed, at build time and at run time, and every address
// is one the proxy serves that very service on: in production, on a branch whose
// name is cut with a hash, on a second push, for an upload and for a pull
// request of a fork.
func TestServiceAddresses(t *testing.T) {
	e := setup(t)
	e.d.AppURL = func(host string) string { return "http://" + host + ":8080" }
	e.b.SetFile("", siteAndAPI)
	check := func(what, environment string, deps map[string]store.Deploy) (site string) {
		t.Helper()
		web, api := e.opened(t, deps["web"]), e.opened(t, deps["api"])
		if web[store.EnvSelfName] != environment || api[store.EnvSelfName] != environment || e.opened(t, deps["store"])[store.EnvSelfName] != environment {
			t.Fatalf("%s: %s = %q and %q", what, store.EnvSelfName, web[store.EnvSelfName], api[store.EnvSelfName])
		}
		if web["VITE_API_URL"] != api[store.EnvSelfURL] || api["WEB_ORIGIN"] != web[store.EnvSelfURL] || web[store.EnvSelfURL] == api[store.EnvSelfURL] {
			t.Fatalf("%s: web %v, api %v", what, web, api)
		}
		if web["STORE_HOST"] != "store" || api["STORE"] != "store:4000" || api["STORE_PORT"] != "4000" || e.opened(t, deps["store"])[store.EnvSelfURL] != "" {
			t.Fatalf("%s: the private service: web %v, api %v", what, web, api)
		}
		for name, url := range map[string]string{"web": web[store.EnvSelfURL], "api": api[store.EnvSelfURL]} {
			host, ok := strings.CutSuffix(strings.TrimPrefix(url, "http://"), ":8080")
			if !ok || served(t, e.d.Router, host) != containerName(deps[name]) {
				t.Fatalf("%s: %s is told %s, which serves something else", what, name, url)
			}
		}
		vals, err := e.d.SecretValues(deps["api"])
		if err != nil || bytes.Contains(bytes.Join(vals, []byte(" ")), []byte("http")) || bytes.Contains(bytes.Join(vals, []byte(" ")), []byte("store")) {
			t.Fatalf("%s: addresses are redacted from logs: %q %v", what, vals, err)
		}
		return web[store.EnvSelfURL]
	}
	prod := check("production", "production", e.release(t, sha("a")))
	if prod != "http://app.example.test:8080" {
		t.Fatalf("production is %s", prod)
	}
	found := false
	for _, r := range e.b.Requests() {
		found = found || r.Env["VITE_API_URL"] == "http://app-api.example.test:8080"
	}
	if !found {
		t.Fatal("the site's build does not get the API's address")
	}

	seen := map[string]string{prod: "production"}
	long := "Feature/" + strings.Repeat("a-very-long-branch-name-", 5)
	first := ""
	for what, pd := range map[string]PreviewDeploy{
		"branch":      {Preview: store.Preview{Branch: "feat"}, SHA: sha("b")},
		"long branch": {Preview: store.Preview{Branch: long}, SHA: sha("b")},
		"upload":      {Upload: &Upload{Dir: t.TempDir(), Who: "harry@example.test", WhoID: "u_1"}},
		"fork":        {Preview: store.Preview{Branch: "main", PR: 5, Fork: true}, SHA: sha("b"), FetchRef: "refs/pull/5/head"},
	} {
		url := check(what, "preview", e.previewAll(t, pd))
		if seen[url] != "" {
			t.Fatalf("%s and %s are both told %s", what, seen[url], url)
		}
		seen[url] = what
		if what == "branch" {
			first = url
		}
	}
	if again := check("second push", "preview", e.previewAll(t, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("c")})); again != first {
		t.Fatalf("a push moved the branch's address from %s to %s", first, again)
	}
}

// In production a verified custom domain that points here is the primary
// service's address: the shortest one, then the first by name. Previews never see it.
func TestServiceAddressCustomDomain(t *testing.T) {
	e := setup(t)
	e.b.SetFile("", siteAndAPI)
	e.release(t, sha("a")) // a domain keeps a file from changing what kind of service it serves
	here := map[string]bool{}
	e.d.PointHere = func(context.Context, store.Project) (map[string]bool, error) { return maps.Clone(here), nil }
	origin := func(commit string) string {
		t.Helper()
		deps := e.release(t, sha(commit))
		if api := e.opened(t, deps["web"])["VITE_API_URL"]; api != "https://app-api.example.test" {
			t.Fatalf("only the primary service has the project's domains, but the API is %s", api)
		}
		return e.opened(t, deps["api"])["WEB_ORIGIN"]
	}
	for _, x := range []struct {
		host   string
		verify bool
		want   string
	}{
		{"a.io", false, "app.example.test"}, // pending: nobody proved it is theirs
		{"www.shop.example", true, "www.shop.example"},
		{"shop.example", true, "shop.example"},
		{"base.example", true, "base.example"},
		{"zoom.example", true, "base.example"},
	} {
		if _, err := e.d.Store.AddDomain(e.p.ID, x.host, store.ChallengeHTTP); err != nil {
			t.Fatal(err)
		}
		if x.verify {
			if err := e.d.Store.VerifyDomain(e.p.ID, x.host); err != nil {
				t.Fatal(err)
			}
		}
		if x.verify { // the TXT record comes first, the switch of the DNS later
			if got := origin("a"); got == "https://"+x.host {
				t.Fatalf("%s is used before it points here", x.host)
			}
		}
		here[x.host] = true
		if got := origin("a"); got != "https://"+x.want {
			t.Fatalf("with %s: %s, want %s", x.host, got, x.want)
		}
	}
	if got := e.opened(t, e.previewAll(t, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("b")})["api"])["WEB_ORIGIN"]; got != "https://app-git-feat.example.test" {
		t.Fatalf("preview: %s", got)
	}
}

// A release asks DNS once and gives every service the same origin, whatever DNS
// says next. No answer changes nothing, in either direction; a hang ends with
// the release's context, before anything is recorded.
func TestServiceAddressDomainState(t *testing.T) {
	e := setup(t)
	e.b.SetFile("", siteAndAPI)
	e.release(t, sha("a"))
	const host = "shop.example"
	if _, err := e.d.Store.AddDomain(e.p.ID, host, store.ChallengeDNS); err != nil {
		t.Fatal(err)
	}
	if err := e.d.Store.VerifyDomain(e.p.ID, host); err != nil {
		t.Fatal(err)
	}
	asked := 0
	var answer map[string]bool
	e.d.PointHere = func(context.Context, store.Project) (map[string]bool, error) {
		asked++
		if asked > 1 {
			return map[string]bool{host: !answer[host]}, nil // what a second question would get
		}
		return answer, nil
	}
	for i, x := range []struct {
		answer map[string]bool
		want   string
	}{
		{nil, "app.example.test"}, // never asked with success: not here yet
		{map[string]bool{host: true}, host},
		{nil, host}, // a failure does not take it away
		{map[string]bool{host: false}, "app.example.test"},
		{nil, "app.example.test"}, // nor bring it back
	} {
		asked, answer = 0, x.answer
		deps := e.release(t, sha("b"))
		web, api := e.opened(t, deps["web"])[store.EnvSelfURL], e.opened(t, deps["api"])["WEB_ORIGIN"]
		if asked != 1 || web != "https://"+x.want || api != web {
			t.Fatalf("release %d: asked %d times, the site is %s and its API lets in %s, want %s", i, asked, web, api, x.want)
		}
	}

	// A deploy that asks in the middle of a release waits with its answer.
	e.d.PointHere = func(context.Context, store.Project) (map[string]bool, error) { return map[string]bool{host: true}, nil }
	unlock := e.d.lock(domainsKey(e.p))
	done := make(chan error, 1)
	go func() { done <- e.d.CheckDomains(context.Background(), e.p) }()
	time.Sleep(50 * time.Millisecond)
	if x, err := e.d.Store.GetDomain(e.p.ID, host); err != nil || x.Reaches {
		t.Fatalf("changed under a release: %+v %v", x, err)
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	e.d.PointHere = func(ctx context.Context, _ store.Project) (map[string]bool, error) {
		<-ctx.Done()
		return nil, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	if rel, err := e.d.PrepareRelease(ctx, e.p.ID, "main", sha("c"), nil); !errors.Is(err, context.Canceled) || len(rel.Deploys) != 0 {
		t.Fatalf("cancelled: %+v %v", rel, err)
	}
	if x, err := e.d.Store.GetDomain(e.p.ID, host); err != nil || !x.Reaches {
		t.Fatalf("a cancelled release changed the domain: %+v %v", x, err)
	}
}

// What the user sets under the same key wins, in each environment on its own.
func TestServiceAddressOverride(t *testing.T) {
	e := setup(t)
	api := e.typed(t, "api", store.TypeWeb, store.ServiceConfig{})
	web, err := e.d.Store.PrimaryService(e.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	by := e.actor(t)
	for _, key := range []string{"PROD", "PV"} {
		if err := e.d.Store.SetServiceLink(by, web, api, key, "url"); err != nil {
			t.Fatal(err)
		}
	}
	e.setEnv(t, "PROD", "mine")
	e.setPreviewEnv(t, "PV", "https://app-api.example.test") // production's, on purpose
	e.setPreviewEnv(t, store.EnvSelfName, "staging")
	got := e.opened(t, deployOK(t, e))
	if got["PROD"] != "mine" || got["PV"] != "https://app-api.example.test" || got[store.EnvSelfName] != "production" {
		t.Fatalf("production: %v", got)
	}
	got = e.opened(t, e.previewAll(t, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("a")})["web"])
	if got["PROD"] != "https://app-api-git-feat.example.test" || got["PV"] != "https://app-api.example.test" || got[store.EnvSelfName] != "staging" {
		t.Fatalf("preview: %v", got)
	}
	deps, err := e.d.Store.ListDeploys(e.p.ID, "", -1)
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(BuildLogPath(e.dataDir, deps[slices.IndexFunc(deps, func(x store.Deploy) bool { return x.PreviewID != "" && x.ServiceID == web.ID })].ID))
	if err != nil || !strings.Contains(string(log), "PV has a value set by hand") || strings.Contains(string(log), "PROD") {
		t.Fatalf("build log: %q %v", log, err)
	}
}

// A branch that takes a key from a service or a database, where production's
// file has hanrel make a value up, gets the link. A value set by hand stays.
func TestPreviewLinkReplacesGenerated(t *testing.T) {
	e := setup(t)
	e.d.Data = &previewDBs{}
	const file = `
databases: [{name: main, engine: postgres}]
services: [{name: web, type: web, env: [{key: A, generate: true}, {key: B, generate: true}, {key: C, generate: true}]}]
`
	e.b.SetFile("", file)
	e.release(t, sha("a"))
	e.setPreviewEnv(t, "C", "mine")
	from := strings.NewReplacer("A, generate: true", "A, fromService: {name: web}", "B, generate: true", "B, fromDatabase: {name: main, property: host}", "C, generate: true", "C, fromService: {name: web}")
	e.b.SetFile("", from.Replace(file))
	got := e.opened(t, e.previewAll(t, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("b")})["web"])
	if got["A"] != "https://app-git-feat.example.test" || got["B"] != "main" || got["C"] != "mine" {
		t.Fatalf("env = %v", got)
	}
}

// A preview that does not run the other service, or runs it without a public
// address, is refused and says so. It never gets production's address.
func TestServiceAddressMissingInPreview(t *testing.T) {
	e := setup(t)
	e.b.SetFile("", `services: [{name: web, type: web}, {name: api, type: web}]`)
	e.release(t, sha("a"))
	extra := e.typed(t, "extra", store.TypeWorker, store.ServiceConfig{})
	api, err := e.d.Store.GetService(e.p.ID, "api")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.d.Store.SetServiceLink(e.actor(t), extra, api, "API", "url"); err != nil {
		t.Fatal(err)
	}
	try := func(file string) ([]store.Deploy, error) {
		e.b.SetFile("", file)
		return e.d.PreparePreview(context.Background(), e.p.ID, PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: sha("b")})
	}
	for file, says := range map[string]string{
		`services: [{name: web, type: web}]`:                                            "which this preview does not run",
		`services: [{name: web, type: web}, {name: api, type: private}]`:                "no public URL",
		`services: [{name: web, type: web}, {name: api, type: worker}]`:                 "has no address",
		`services: [{name: web, type: web, env: [{key: A, fromService: {name: api}}]}]`: "not under services in this file",
	} {
		deps, err := try(file)
		if err != nil || len(deps) != 1 || deps[0].Status != "failed" || !strings.Contains(deps[0].Error, says) {
			t.Fatalf("%s: %+v %v", file, deps, err)
		}
		if !strings.Contains(says, "file") && (!strings.Contains(deps[0].Error, "service extra") || !strings.Contains(deps[0].Error, "API comes from service api")) {
			t.Fatalf("the error does not name the services and the key: %s", deps[0].Error)
		}
	}
	// One the branch renames or adds is found under the branch's own name.
	deps, err := try(`services: [{name: web, type: web}, {name: api, type: static}, {name: new, type: web, env: [{key: A, fromService: {name: api}}]}]`)
	if err != nil || len(deps) != 4 {
		t.Fatalf("%+v %v", deps, err)
	}
	for _, dep := range deps {
		env := e.opened(t, dep)
		for _, key := range []string{"API", "A"} {
			if v, ok := env[key]; ok && v != "https://app-api-git-feat.example.test" {
				t.Fatalf("%s = %s", key, v)
			}
		}
	}
	// With a value set for previews the link is not needed.
	if err := e.d.Store.SetEnv(extra.ID, store.EnvPreview, "API", sealFor(t, e, "x")); err != nil {
		t.Fatal(err)
	}
	if deps, err := try(`services: [{name: web, type: web}]`); err != nil || len(deps) != 2 {
		t.Fatalf("with a value: %+v %v", deps, err)
	}
}

// A service others take the address of cannot be deleted, unless one push takes
// both the service and the reference out of the file.
func TestDeleteReferencedService(t *testing.T) {
	e := setup(t)
	e.b.SetFile("", siteAndAPI)
	e.release(t, sha("a"))
	api, err := e.d.Store.GetService(e.p.ID, "api")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.d.DeleteService(context.Background(), api, true); !errors.Is(err, store.ErrReferenced) || !strings.Contains(err.Error(), "web (VITE_API_URL)") {
		t.Fatalf("delete: %v", err)
	}
	if !strings.Contains(strings.Join(e.r.Running(), " "), " ") {
		t.Fatal("a refused deletion stopped something")
	}
	e.b.SetFile("", `services: [{name: web, type: static}]`)
	if dep := e.release(t, sha("b"))["web"]; dep.Status != "live" || e.opened(t, dep)["VITE_API_URL"] != "" {
		t.Fatalf("release: %+v", dep)
	}
	for _, name := range []string{"api", "store"} { // api, which has links of its own, first
		svc, err := e.d.Store.GetService(e.p.ID, name)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.d.DeleteService(context.Background(), svc, true); err != nil {
			t.Fatalf("delete %s: %v", name, err)
		}
	}
}
