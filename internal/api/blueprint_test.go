package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/deploy/deploytest"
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

// A service only a branch has is not one of the project's: no route finds it.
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
			if w := f.req(t, rt.method, rt.path, f.tokA, rt.body); w.Code != 404 {
				t.Errorf("%s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
			}
		}
	}
	if w := f.req(t, "POST", "/api/projects/alpha/services", f.tokA, `{"name":"new","type":"private"}`); w.Code != 201 {
		t.Fatalf("the name is free: %d %s", w.Code, w.Body)
	}
}
