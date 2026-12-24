package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/deploy/deploytest"
	"github.com/blameharry/hanrel/internal/store"
)

// serviceRoutesOf are every route that names a service of p.
func serviceRoutesOf(p store.Project, svc string) []route {
	base := "/api/projects/" + p.Name + "/services"
	return []route{
		{"GET", base, ""},
		{"POST", base, `{"name":"extra","type":"web"}`},
		{"GET", base + "/" + svc, ""},
		{"PATCH", base + "/" + svc, `{"port":4000}`},
		{"POST", base + "/" + svc + "/deploys", `{}`},
		{"GET", base + "/" + svc + "/deploys", ""},
		{"PUT", base + "/" + svc + "/env/KEY", `{"value":"x"}`},
		{"GET", base + "/" + svc + "/env", ""},
		{"DELETE", base + "/" + svc + "/env/KEY", ""},
		{"DELETE", base + "/" + svc, ""},
	}
}

func mkService(t *testing.T, f fixture, p store.Project, name string) store.Service {
	t.Helper()
	svc, err := f.st.CreateService(store.Service{ProjectID: p.ID, Name: name, Type: store.TypeWeb})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestServiceAuthz(t *testing.T) {
	f := setup(t)
	mine, theirs := mkService(t, f, f.a, "side"), mkService(t, f, f.a2, "side")
	for _, ref := range []string{"side", theirs.ID} {
		for _, rt := range serviceRoutesOf(f.a2, ref) {
			for who, tok := range map[string]string{"another team": f.tokB, "another project": f.tokScop} {
				if w := f.req(t, rt.method, rt.path, tok, rt.body); w.Code != 404 {
					t.Errorf("%s: %s %s: %d %s", who, rt.method, rt.path, w.Code, w.Body)
				}
			}
		}
	}
	// A project the token may use never reaches another project's service.
	for _, rt := range serviceRoutesOf(f.a, theirs.ID) {
		if !strings.Contains(rt.path, theirs.ID) {
			continue
		}
		if w := f.req(t, rt.method, rt.path, f.tokA, rt.body); w.Code != 404 {
			t.Errorf("wrong project: %s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
		}
	}
	if _, err := f.st.GetService(f.a2.ID, theirs.ID); err != nil {
		t.Fatalf("a refused request deleted the service: %v", err)
	}
	// Each route needs its own action.
	plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"audit:read"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, rt := range serviceRoutesOf(f.a, "side") {
		if w := f.req(t, rt.method, rt.path, plain, rt.body); w.Code != 403 {
			t.Errorf("no action: %s %s: %d", rt.method, rt.path, w.Code)
		}
	}
	// And the owner's token passes all of them.
	for _, rt := range serviceRoutesOf(f.a, mine.ID) {
		if w := f.req(t, rt.method, rt.path, f.tokScop, rt.body); w.Code >= 300 {
			t.Errorf("own: %s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
		}
	}
}

// A member uses services as they use projects, another team's owner not at
// all, and rights lost while a request is held open are gone when it
// finishes: on every service route.
func TestServiceRoles(t *testing.T) {
	f := setup(t)
	f.setupOwner(t)
	mine := mkService(t, f, f.a, "side")
	m := f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember)
	other := f.user(t, "b@example.test", f.teamB, store.RoleOwner)
	late := f.user(t, "late@example.test", store.DefaultTeam, store.RoleOwner)
	for _, rt := range serviceRoutesOf(f.a, mine.ID) {
		other.want(t, 404, rt.method, rt.path, rt.body)
		if rt.body == "" {
			continue
		}
		f.sql(t, `INSERT OR IGNORE INTO memberships (user_id, team_id, role, created_at) VALUES ('u_late@example.test', ?, 'owner', 1)`, store.DefaultTeam)
		if c := late.late(t, rt.method, rt.path, rt.body, func() { f.sql(t, `DELETE FROM memberships WHERE user_id = 'u_late@example.test'`) }); c != 404 {
			t.Errorf("removed during %s %s: %d", rt.method, rt.path, c)
		}
	}
	for _, rt := range serviceRoutesOf(f.a, mine.ID) {
		if w := m.do(t, rt.method, rt.path, rt.body); w.Code >= 300 {
			t.Errorf("member: %s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
		}
	}
}

func TestServiceAPI(t *testing.T) {
	f := setup(t)
	runner := f.d.Runner.(*deploytest.Runner)
	w := f.req(t, "POST", "/api/projects/alpha/services", f.tokA, `{"name":"api","type":"web","config":{"port":4000,"command":["node","api.js"],"memoryMB":256}}`)
	var svc store.Service
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &svc) != nil || svc.Host != "alpha-api" || svc.Config.Port != 4000 || svc.Primary {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	for body, code := range map[string]int{
		`{"name":"api","type":"web"}`:                               409, // the name
		`{"name":"x","type":"database"}`:                            400,
		`{"name":"x","type":"worker","config":{"port":80}}`:         400, // it listens on nothing
		`{"name":"X","type":"web"}`:                                 400,
		`{"name":"git-x","type":"web"}`:                             400, // a preview host of alpha
		`{"name":"x","type":"web","config":{"port":-1}}`:            400,
		`{"name":"x","type":"web","config":{"privileged":true}}`:    400,
		`{"name":"x","type":"web","host":"other","primary":true}`:   400,
		`{"name":"x","type":"web","config":{"command":"rm -rf /"}}`: 400, // an argv, never a string
	} {
		if w := f.req(t, "POST", "/api/projects/alpha/services", f.tokA, body); w.Code != code {
			t.Errorf("create %s: %d %s", body, w.Code, w.Body)
		}
	}
	if w := f.req(t, "POST", "/api/projects", f.tokA, `{"name":"alpha-api","repoUrl":"https://140.82.112.3/x/b.git"}`); w.Code != 409 {
		t.Fatalf("project on a service host: %d %s", w.Code, w.Body)
	}

	// PATCH keeps what it does not name.
	w = f.req(t, "PATCH", "/api/projects/alpha/services/api", f.tokA, `{"healthPath":"/healthz"}`)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &svc) != nil || svc.Config.HealthPath != "/healthz" || svc.Config.Port != 4000 || svc.Config.MemoryMB != 256 {
		t.Fatalf("patch: %d %s", w.Code, w.Body)
	}

	// Env and deploys belong to the service alone.
	if w := f.req(t, "PUT", "/api/projects/alpha/services/api/env/K", f.tokA, `{"value":"for-api"}`); w.Code != 204 {
		t.Fatalf("env: %d %s", w.Code, w.Body)
	}
	if env, _ := f.st.Env(primary(t, f.st, f.a.ID), store.EnvProduction); len(env) != 0 {
		t.Fatal("the primary service got another service's env")
	}
	w = f.req(t, "POST", "/api/projects/alpha/services/api/deploys", f.tokA, `{}`)
	var dep store.Deploy
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &dep) != nil || dep.ServiceID != svc.ID || dep.Config.Port != 4000 {
		t.Fatalf("deploy: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	specs := runner.Specs()
	if s := specs[len(specs)-1]; s.Port != 4000 || s.Env["K"] != "for-api" || s.Env["PORT"] != "4000" || s.Entrypoint[0] != "node" || s.Limits.MemoryBytes != 256<<20 {
		t.Fatalf("spec = %+v", s)
	}
	list := func(path string) (ds []store.Deploy) {
		w := f.req(t, "GET", path, f.tokA, "")
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &ds) != nil {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		return ds
	}
	if ds := list("/api/projects/alpha/services/api/deploys"); len(ds) != 1 || ds[0].ID != dep.ID {
		t.Fatalf("service deploys = %+v", ds)
	}
	if ds := list("/api/projects/alpha/deploys"); len(ds) != 2 {
		t.Fatalf("project deploys = %+v", ds)
	}

	if w := f.req(t, "DELETE", "/api/projects/alpha/services/web", f.tokA, ""); w.Code != 409 {
		t.Fatalf("delete the primary: %d %s", w.Code, w.Body)
	}
	if w := f.req(t, "DELETE", "/api/projects/alpha/services/api", f.tokA, ""); w.Code != 204 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if n := len(runner.Running()); n != 1 {
		t.Fatalf("%d containers run after the delete, want the primary's", n)
	}
	if w := f.req(t, "POST", "/api/deploys/"+dep.ID+"/rollback", f.tokA, ""); w.Code != 409 {
		t.Fatalf("rollback of a deleted service: %d %s", w.Code, w.Body)
	}
}

// A service hanrel.yaml declares is read only, but still deploys and takes env.
func TestManagedServiceReadOnly(t *testing.T) {
	f := setup(t)
	svc, err := f.st.CreateService(store.Service{ProjectID: f.a.ID, Name: "api", Type: store.TypeWeb, ManagedBy: "blueprint"})
	if err != nil {
		t.Fatal(err)
	}
	for _, rt := range serviceRoutesOf(f.a, svc.Name) {
		want := 409
		if (rt.method != "PATCH" && rt.method != "DELETE") || strings.Contains(rt.path, "/env/") { // env stays editable
			continue
		}
		if w := f.req(t, rt.method, rt.path, f.tokA, rt.body); w.Code != want {
			t.Errorf("%s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
		}
	}
	if _, err := f.d.PrepareService(svc, "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Deploy(context.Background(), f.a.ID, "main"); err != nil {
		t.Fatal(err)
	}
}

// Deleting a service with a disk needs an explicit deleteDisk=true.
func TestDeleteServiceWithDisk(t *testing.T) {
	f := setup(t)
	runner := f.d.Runner.(*deploytest.Runner)
	const path = "/api/projects/alpha/services/jobs"
	w := f.req(t, "POST", "/api/projects/alpha/services", f.tokA, `{"name":"jobs","type":"worker","config":{"diskPath":"/data"}}`)
	if w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if w := f.req(t, "POST", path+"/deploys", f.tokA, `{}`); w.Code != 202 {
		t.Fatalf("deploy: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	specs := runner.Specs()
	vol := specs[len(specs)-1].Volume
	// Dropping the path from the settings does not make the data disposable.
	if w := f.req(t, "PATCH", path, f.tokA, `{"diskPath":""}`); w.Code != 200 {
		t.Fatalf("patch: %d %s", w.Code, w.Body)
	}
	if w := f.req(t, "DELETE", path, f.tokA, ""); w.Code != 409 || !strings.Contains(w.Body.String(), "deleteDisk") {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if has, _ := runner.VolumeExists(context.Background(), vol.Name); !has || len(runner.Running()) != 2 {
		t.Fatal("a refused delete touched the service")
	}
	if w := f.req(t, "DELETE", path+"?deleteDisk=true", f.tokA, ""); w.Code != 204 {
		t.Fatalf("delete with its disk: %d %s", w.Code, w.Body)
	}
	if has, _ := runner.VolumeExists(context.Background(), vol.Name); has {
		t.Fatal("the disk survived")
	}
}

// A changed service names what changed, and no value: a command can hold a
// secret.
func TestAuditNamesWhatChanged(t *testing.T) {
	f := setup(t)
	if w := f.req(t, "PATCH", "/api/projects/alpha/services/web", f.tokA, `{"sleep":"on","command":["run","--key=topsecretvalue"]}`); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	es, err := f.st.ListAudit(store.DefaultTeam, 1)
	if err != nil || es[0].Action != "services:update" || !strings.HasSuffix(es[0].Target, " changes=command,sleep") || strings.Contains(es[0].Target, "topsecret") {
		t.Fatalf("%+v %v", es, err)
	}
}
