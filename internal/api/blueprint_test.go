package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/deploy/deploytest"
	"github.com/blameharry/hanrel/internal/github/githubtest"
	"github.com/blameharry/hanrel/internal/store"
)

func TestReleaseAPI(t *testing.T) {
	f := setup(t)
	b := f.d.Builder.(*deploytest.Builder)
	b.SetFile("", `services: [{name: web, type: web, port: 8080, env: [{key: LEVEL, value: info}]}, {name: api, type: private}]`)
	for _, rt := range []route{{"POST", "/api/projects/alpha2/releases", `{}`}, {"GET", "/api/projects/alpha2/blueprint", ""}} {
		for who, tok := range map[string]string{"another team": f.tokB, "another project": f.tokScop} {
			if w := f.req(t, rt.method, rt.path, tok, rt.body); w.Code != 404 {
				t.Errorf("%s: %s %s: %d %s", who, rt.method, rt.path, w.Code, w.Body)
			}
		}
	}
	// Applying the file changes services, which deploys:create alone may not.
	for _, action := range []string{"deploys:create", "projects:update"} {
		plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{action}})
		if err != nil {
			t.Fatal(err)
		}
		if w := f.req(t, "POST", "/api/projects/alpha/releases", plain, `{}`); w.Code != 403 {
			t.Errorf("only %s: %d %s", action, w.Code, w.Body)
		}
	}

	w := f.req(t, "POST", "/api/projects/alpha/releases", f.tokA, `{}`)
	var res struct{ Deploys []store.Deploy }
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &res) != nil || len(res.Deploys) != 2 {
		t.Fatalf("release: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	for _, d := range res.Deploys {
		if got, _ := f.st.GetDeploy(d.ID); got.Status != "live" {
			t.Fatalf("deploy = %+v", got)
		}
	}

	// Declared services and values are read only; everything else still works.
	for _, tc := range []struct {
		route
		want int
	}{
		{route{"PATCH", "/api/projects/alpha/services/web", `{"port":1}`}, 409},
		{route{"DELETE", "/api/projects/alpha/services/api", ""}, 409},
		{route{"PUT", "/api/projects/alpha/env/LEVEL", `{"value":"x"}`}, 409},
		{route{"PUT", "/api/projects/alpha/env/OTHER", `{"value":"hidden-value"}`}, 204},
		{route{"POST", "/api/projects/alpha/services/api/deploys", `{}`}, 202},
	} {
		if w := f.req(t, tc.method, tc.path, f.tokA, tc.body); w.Code != tc.want {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body)
		}
	}
	f.s.Wait()
	w = f.req(t, "GET", "/api/projects/alpha/blueprint", f.tokScop, "")
	if out := w.Body.String(); w.Code != 200 || !strings.Contains(out, "key: OTHER") || !strings.Contains(out, "port: 8080") || strings.Contains(out, "hidden-value") {
		t.Fatalf("export: %d\n%s", w.Code, out)
	}

	// What leaves the file is named, not deployed.
	b.SetFile("", `services: [{name: web, type: web, port: 8080, env: [{key: OTHER, sync: false}]}]`)
	w = f.req(t, "POST", "/api/projects/alpha/releases", f.tokA, `{}`)
	var left struct {
		Deploys []store.Deploy
		Left    []string
	}
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &left) != nil || len(left.Deploys) != 1 || len(left.Left) != 1 || left.Left[0] != "api" {
		t.Fatalf("api left the file: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	b.SetFile("", "services: {}")
	w = f.req(t, "POST", "/api/projects/alpha/releases", f.tokA, `{}`)
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &res) != nil || len(res.Deploys) != 1 || res.Deploys[0].Status != "failed" || !strings.Contains(res.Deploys[0].Error, "hanrel.yaml") {
		t.Fatalf("bad file: %d %s", w.Code, w.Body)
	}
}

// A service only a branch has is not one of the project's: no route finds it,
// but the one that lists its deploys (and its runs: TestPreviewOnlyCron).
func TestPreviewOnlyService(t *testing.T) {
	f := setup(t)
	pv, err := f.st.EnsurePreview(store.Preview{ProjectID: f.a.ID, Branch: "feat", Label: "alpha-git-feat"})
	if err != nil {
		t.Fatal(err)
	}
	svcs, err := f.st.PreviewServices(pv, []store.Declared{{Name: "new", Type: store.TypeWorker}})
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"new", svcs[0].ID} {
		for _, rt := range serviceRoutesOf(f.a, ref) {
			if !strings.Contains(rt.path, ref) {
				continue
			}
			want := 404
			if rt.method == "GET" && strings.HasSuffix(rt.path, "/deploys") {
				want = 200
			}
			if w := f.req(t, rt.method, rt.path, f.tokA, rt.body); w.Code != want {
				t.Errorf("%s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
			}
		}
	}
	if w := f.req(t, "POST", "/api/projects/alpha/services", f.tokA, `{"name":"new","type":"private"}`); w.Code != 201 {
		t.Fatalf("the name is free: %d %s", w.Code, w.Body)
	}
}

// Members release and export as they deploy, another team's owner does not,
// and a release held open does not keep the rights its caller had.
func TestReleaseRoles(t *testing.T) {
	f := setup(t)
	f.setupOwner(t)
	m := f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember)
	other := f.user(t, "b@example.test", f.teamB, store.RoleOwner)
	late := f.user(t, "late@example.test", store.DefaultTeam, store.RoleOwner)
	for _, rt := range []route{{"POST", "/api/projects/alpha/releases", `{}`}, {"GET", "/api/projects/alpha/blueprint", ""}} {
		other.want(t, 404, rt.method, rt.path, rt.body)
		if w := m.do(t, rt.method, rt.path, rt.body); w.Code >= 300 {
			t.Errorf("member: %s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
		}
	}
	remove := func() { f.sql(t, `DELETE FROM memberships WHERE user_id = 'u_late@example.test'`) }
	if c := late.late(t, "POST", "/api/projects/alpha/releases", `{}`, remove); c != 404 {
		t.Errorf("removed during a release: %d", c)
	}
}

// What hanrel.yaml sets is listed as its own, can be revealed, and cannot be
// deleted here; a value set here is not affected.
func TestFileEnv(t *testing.T) {
	f := setup(t)
	own := f.setupOwner(t)
	own.reauth(t)
	own.want(t, 204, "PUT", "/api/projects/alpha/env/OWN", `{"value":"mine"}`)
	b := f.d.Builder.(*deploytest.Builder)
	release := func(file string) {
		b.SetFile("", file)
		own.want(t, 202, "POST", "/api/projects/alpha/releases", `{}`)
		f.s.Wait()
	}
	list := func() string {
		return strings.TrimSpace(own.want(t, 200, "GET", "/api/projects/alpha/env", "").Body.String())
	}
	const path = "/api/projects/alpha/env/LEVEL"
	// A generated value the file then covers is listed once, as the file's.
	release(`services: [{name: web, type: web, env: [{key: LEVEL, generate: true}]}]`)
	if s := list(); !strings.Contains(s, `{"key":"LEVEL","environment":"production"}`) {
		t.Fatalf("generated: %s", s)
	}
	release(`services: [{name: web, type: web, env: [{key: LEVEL, value: info}]}]`)
	if s := list(); strings.Count(s, `"key":"LEVEL","environment":"production"`) != 1 || !strings.Contains(s, `{"key":"LEVEL","environment":"production","managedBy":"blueprint"}`) || !strings.Contains(s, `{"key":"OWN","environment":"production"}`) {
		t.Fatalf("list: %s", s)
	}
	if v := field(t, own.want(t, 200, "POST", path+"/reveal", ""), "value"); v != "info" {
		t.Fatalf("reveals %q", v)
	}
	if w := own.want(t, 409, "DELETE", path, ""); !strings.Contains(w.Body.String(), "hanrel.yaml") {
		t.Fatal(w.Body)
	}
	if v := field(t, own.want(t, 200, "POST", path+"/reveal", ""), "value"); v != "info" {
		t.Fatalf("after the refused delete: %q", v)
	}
	own.want(t, 204, "DELETE", "/api/projects/alpha/env/OWN", "")
}

// Importing a repo with a hanrel.yaml runs what the file declares, on the
// project's own host, not the placeholder a project starts with.
func TestImportBlueprint(t *testing.T) {
	f := setup(t)
	gh := githubtest.New(t)
	f.s.GitHub = gh.Client()
	gh.AddRepo("acme", "web", 42, 7)
	f.req(t, "POST", "/api/github/app", f.tokA, `{"code":"c"}`)
	f.d.Builder.(*deploytest.Builder).SetFile("", `services: [{name: jobs, type: worker}, {name: docs, type: static}]`)
	w := f.req(t, "POST", "/api/import", f.tokA, `{"repo":"acme/web","name":"shop"}`)
	if w.Code != 202 {
		t.Fatalf("import: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	p, err := f.st.GetProject(store.DefaultTeam, "shop")
	if err != nil {
		t.Fatal(err)
	}
	svcs, err := f.st.ListServices(p.ID)
	if err != nil || len(svcs) != 2 || svcs[0].Name != "docs" || !svcs[0].Primary || svcs[0].Host != "shop" {
		t.Fatalf("services: %+v %v", svcs, err)
	}
	if id := field(t, w, "serviceId"); id != svcs[0].ID {
		t.Fatalf("answered with a deploy of %s, not of the primary service", id)
	}
	for _, svc := range svcs {
		if _, err := f.st.LiveDeploy(svc.ID); err != nil {
			t.Errorf("%s: %v", svc.Name, err)
		}
	}
}

// A preview deploy of a service only its branch declares shows its address.
func TestPreviewOnlyServiceURL(t *testing.T) {
	f := setup(t)
	f.d.PreviewDomain = "preview.test"
	f.d.Builder.(*deploytest.Builder).SetFile("", `services: [{name: web, type: web}, {name: new, type: web}]`)
	deps, err := f.d.PreparePreview(t.Context(), f.a.ID, deploy.PreviewDeploy{Preview: store.Preview{Branch: "feat"}, SHA: strings.Repeat("a", 40)})
	if err != nil || len(deps) != 2 {
		t.Fatalf("%d deploys, %v", len(deps), err)
	}
	urls := map[string]bool{}
	for _, d := range deps {
		if _, err := f.d.Execute(t.Context(), d); err != nil {
			t.Fatal(err)
		}
		one := field(t, f.req(t, "GET", "/api/deploys/"+d.ID, f.tokA, ""), "url")
		if !f.d.Router.Has(strings.TrimPrefix(one, "https://")) {
			t.Errorf("%q is not served", one)
		}
		urls[one] = true
		if s := f.req(t, "GET", "/api/projects/alpha/deploys", f.tokA, "").Body.String(); !strings.Contains(s, `"url":"`+one+`"`) {
			t.Errorf("the list lacks %s: %s", one, s)
		}
	}
	if len(urls) != 2 {
		t.Fatalf("two services, one address: %v", urls)
	}
}
