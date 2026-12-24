package api

import (
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/store"
)

func serviceLinkRoutes(p store.Project) []route {
	base := "/api/projects/" + p.Name + "/services/web/service-links"
	return []route{{"PUT", base + "/KEY", `{"service":"web"}`}, {"GET", base, ""}, {"DELETE", base + "/KEY", ""}}
}

func TestServiceLinkAuthz(t *testing.T) {
	f := setup(t)
	for _, rt := range serviceLinkRoutes(f.a2) {
		for who, tok := range map[string]string{"another team": f.tokB, "another project": f.tokScop} {
			if w := f.req(t, rt.method, rt.path, tok, rt.body); w.Code != 404 {
				t.Errorf("%s: %s: %d %s", who, rt.method, w.Code, w.Body)
			}
		}
	}
	for _, rt := range serviceLinkRoutes(f.a) {
		need := "env:write"
		if rt.method == "GET" {
			need = "env:read"
		}
		var others []string
		for _, a := range allActions {
			if a != need {
				others = append(others, a)
			}
		}
		plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: others})
		if err != nil {
			t.Fatal(err)
		}
		if w := f.req(t, rt.method, rt.path, plain, rt.body); w.Code != 403 {
			t.Errorf("without %s: %s: %d", need, rt.method, w.Code)
		}
	}
	for _, rt := range serviceLinkRoutes(f.a) {
		if w := f.req(t, rt.method, rt.path, f.tokScop, rt.body); w.Code >= 300 {
			t.Errorf("own: %s: %d %s", rt.method, w.Code, w.Body)
		}
	}
}

func TestServiceLinkAPI(t *testing.T) {
	f := setup(t)
	withData(t, f)
	mkDatabase(t, f, f.a)
	const base = "/api/projects/alpha/services"
	do := func(want int, method, path, body string) string {
		t.Helper()
		w := f.req(t, method, path, f.tokA, body)
		if w.Code != want {
			t.Fatalf("%s %s %s: %d %s, want %d", method, path, body, w.Code, w.Body, want)
		}
		return w.Body.String()
	}
	do(201, "POST", base, `{"name":"api","type":"private"}`)
	do(201, "POST", "/api/projects/alpha2/services", `{"name":"theirs","type":"web"}`)
	theirs, err := f.st.GetService(f.a2.ID, "theirs")
	if err != nil {
		t.Fatal(err)
	}
	// A reference stays inside its project, by name and by ID.
	for _, ref := range []string{"theirs", theirs.ID, "nope", ""} {
		do(404, "PUT", base+"/web/service-links/K", `{"service":"`+ref+`"}`)
	}
	if got := do(400, "PUT", base+"/web/service-links/K", `{"service":"api"}`); !strings.Contains(got, "no public URL") {
		t.Fatal(got)
	}
	do(400, "PUT", base+"/web/service-links/1K", `{"service":"web"}`)
	do(204, "PUT", base+"/web/service-links/API", `{"service":"api","property":"hostport"}`)
	if got := do(200, "GET", base+"/web/service-links", ""); !strings.Contains(got, `{"key":"API","property":"hostport","service":"api","managed":false}`) {
		t.Fatal(got)
	}
	if got := do(409, "DELETE", base+"/api", ""); !strings.Contains(got, "web (API)") {
		t.Fatal(got)
	}
	// One key is linked to one thing: the last one set.
	do(204, "PUT", base+"/web/links/API", `{"database":"main"}`)
	if got := do(200, "GET", base+"/web/service-links", ""); strings.TrimSpace(got) != "[]" {
		t.Fatal(got)
	}
	do(204, "PUT", base+"/web/service-links/API", `{"service":"api","property":"host"}`)
	if got := do(200, "GET", base+"/web/links", ""); strings.Contains(got, `"API"`) {
		t.Fatal(got)
	}
	if got := do(200, "GET", "/api/projects/alpha/blueprint", ""); !strings.Contains(got, "fromService:") {
		t.Fatal(got)
	}
	// What hanrel.yaml set is read only here.
	decl := []store.Declared{{Name: "web", Type: store.TypeWeb, ServiceLinks: map[string]store.DeclaredServiceLink{"API": {Service: "api", Property: "host"}}}, {Name: "api", Type: store.TypePrivate}}
	if _, _, err := f.st.ApplyBlueprint(f.a.ID, "c1", decl, nil); err != nil {
		t.Fatal(err)
	}
	do(409, "PUT", base+"/web/service-links/API", `{"service":"web"}`)
	do(409, "PUT", base+"/web/links/API", `{"database":"main"}`)
	do(409, "DELETE", base+"/web/service-links/API", "")
	do(409, "PUT", "/api/projects/alpha/env/API", `{"value":"x"}`)
	do(204, "PUT", "/api/projects/alpha/env/API?environment=preview", `{"value":"x"}`)
	do(400, "PUT", base+"/web/links/HANREL_ENV", `{"database":"main"}`)
	// And the file refuses to take over what the API set to something else.
	do(204, "PUT", base+"/web/service-links/OTHER", `{"service":"web"}`)
	decl[0].ServiceLinks["OTHER"] = store.DeclaredServiceLink{Service: "api", Property: "host"}
	if _, _, err := f.st.ApplyBlueprint(f.a.ID, "c2", decl, nil); err == nil || !strings.Contains(err.Error(), "OTHER") {
		t.Fatalf("clash: %v", err)
	}
}
