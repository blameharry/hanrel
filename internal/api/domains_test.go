package api

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/domains"
	"github.com/blameharry/hanrel/internal/store"
)

const domainsPath = "/api/projects/alpha/domains"

func TestDomainLifecycleAPI(t *testing.T) {
	f := setup(t)
	txt := map[string][]string{}
	f.s.Domains.LookupTXT = func(_ context.Context, n string) ([]string, error) {
		if v := txt[n]; v != nil {
			return v, nil
		}
		return nil, errors.New("no such host")
	}
	w := f.req(t, "POST", domainsPath, f.tokA, `{"host":"WWW.Shop.org."}`)
	var d domainView
	if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil || w.Code != 201 || d.Host != "www.shop.org" || d.Status != "pending" || d.Challenge != "http-01" || d.Record.Name != "_hanrel.www.shop.org" {
		t.Fatalf("add: %d %s", w.Code, w.Body)
	}
	for body, code := range map[string]int{
		`{"host":"www.shop.org"}`: 409, `{"host":"beta.example.test"}`: 400, `{"host":"10.0.0.1"}`: 400,
		`{"host":"a.org","challenge":"dns-01"}`: 400, `{"host":"a.org","challenge":"x"}`: 400,
	} {
		if w := f.req(t, "POST", domainsPath, f.tokA, body); w.Code != code {
			t.Errorf("add %s: %d %s", body, w.Code, w.Body)
		}
	}
	if w := f.req(t, "POST", domainsPath+"/www.shop.org/verify", f.tokA, ""); w.Code != 422 || f.d.Router.Has("www.shop.org") {
		t.Fatalf("unproven: %d %s", w.Code, w.Body)
	}
	txt[d.Record.Name+"."] = []string{d.Record.Value}
	if w := f.req(t, "POST", domainsPath+"/www.shop.org/verify", f.tokA, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"verified"`) || !f.d.Router.Has("www.shop.org") {
		t.Fatalf("proven: %d %s", w.Code, w.Body)
	}
	// Held: another team and another project of the same team are refused.
	if _, err := f.st.CreateProject(store.Project{TeamID: f.teamB, Name: "bravo", RepoURL: "https://203.0.113.10/x/b.git"}); err != nil {
		t.Fatal(err)
	}
	for tok, project := range map[string]string{f.tokB: "bravo", f.tokA: "alpha2"} {
		w := f.req(t, "POST", "/api/projects/"+project+"/domains", tok, `{"host":"www.shop.org"}`)
		if w.Code != 409 || strings.Contains(w.Body.String(), "alpha") {
			t.Errorf("%s claims a held host: %d %s", project, w.Code, w.Body)
		}
	}
	// Nor can they verify, remove or see it through their own or its project.
	for _, tok := range []string{f.tokB} {
		for _, rt := range []route{{"GET", domainsPath, ""}, {"POST", domainsPath + "/www.shop.org/verify", ""}, {"DELETE", domainsPath + "/www.shop.org", ""}, {"DELETE", "/api/projects/bravo/domains/www.shop.org", ""}} {
			if w := f.req(t, rt.method, rt.path, tok, rt.body); w.Code != 404 {
				t.Errorf("%s %s: %d", rt.method, rt.path, w.Code)
			}
		}
	}
	if w := f.req(t, "DELETE", "/api/projects/alpha2/domains/www.shop.org", f.tokA, ""); w.Code != 404 || !f.d.Router.Has("www.shop.org") {
		t.Fatalf("removed through another project: %d", w.Code)
	}
	readOnly, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"projects:read"}})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "GET", domainsPath, readOnly, ""); w.Code != 200 || !strings.Contains(w.Body.String(), "www.shop.org") {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	if w := f.req(t, "DELETE", domainsPath+"/www.shop.org", readOnly, ""); w.Code != 403 {
		t.Fatalf("read only token removes: %d", w.Code)
	}
	if w := f.req(t, "DELETE", domainsPath+"/www.shop.org", f.tokA, ""); w.Code != 204 || f.d.Router.Has("www.shop.org") {
		t.Fatalf("remove: %d %s", w.Code, w.Body)
	}
	es, err := f.st.ListAudit(store.DefaultTeam, 100)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range es {
		seen[e.Action] = true
	}
	for _, a := range []string{"domains:add", "domains:verify", "domains:remove"} {
		if !seen[a] {
			t.Errorf("no %s audit entry", a)
		}
	}
}

// The box owner frees a host whose domain changed hands; the new owner then
// verifies it. Nobody else can, and both teams see it in their audit log.
func TestReleaseDomain(t *testing.T) {
	f := setup(t)
	bravo, err := f.st.CreateProject(store.Project{TeamID: f.teamB, Name: "bravo", RepoURL: "https://203.0.113.10/x/b.git"})
	if err != nil {
		t.Fatal(err)
	}
	const host, path = "www.shop.org", "/api/domains/www.shop.org"
	if w := f.req(t, "DELETE", path, f.tokA, ""); w.Code != 404 {
		t.Fatalf("nobody holds it: %d", w.Code)
	}
	if _, err := f.st.AddDomain(bravo.ID, host, store.ChallengeHTTP); err != nil {
		t.Fatal(err)
	}
	if err := f.st.VerifyDomain(bravo.ID, host); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Domains.Load(); err != nil {
		t.Fatal(err)
	}
	f.d.Router.Set("bravo.example.test", "127.0.0.1:1")
	noAdmin, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"projects:update"}})
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		tok  string
		code int
	}{"holder's team": {f.tokB, 404}, "project scoped": {f.tokScop, 404}, "without settings:admin": {noAdmin, 403}} {
		if w := f.req(t, "DELETE", path, c.tok, ""); w.Code != c.code || !f.d.Router.Has(host) {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if w := f.req(t, "DELETE", path, f.tokA, ""); w.Code != 204 || f.d.Router.Has(host) {
		t.Fatalf("release: %d %s", w.Code, w.Body)
	}
	for _, team := range []string{store.DefaultTeam, f.teamB} {
		es, err := f.st.ListAudit(team, 1)
		if err != nil || len(es) != 1 || es[0].Action != "domains:release" || es[0].Target != "bravo "+host {
			t.Errorf("audit of %s = %+v, %v", team, es, err)
		}
	}
	if _, err := f.st.AddDomain(f.a.ID, host, store.ChallengeHTTP); err != nil {
		t.Fatalf("the new owner cannot claim it: %v", err)
	}
	if err := f.st.VerifyDomain(f.a.ID, host); err != nil {
		t.Fatal(err)
	}
}

// Whoever lost their access while hanrel waited for DNS verifies nothing: a
// removed member, a signed out session and a revoked token alike.
func TestVerifyDomainChecksCallerAfterLookup(t *testing.T) {
	for name, lose := range map[string]func(fixture, *testing.T){
		"removed member": func(f fixture, t *testing.T) { f.sql(t, `DELETE FROM memberships WHERE user_id = 'u_m@example.test'`) },
		"signed out":     func(f fixture, t *testing.T) { f.sql(t, `DELETE FROM sessions WHERE user_id = 'u_m@example.test'`) },
		"revoked token":  func(f fixture, t *testing.T) { f.sql(t, `UPDATE tokens SET revoked_at = 1 WHERE id = ?`, f.tokAID) },
		"nothing":        nil,
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.setupOwner(t)
			b := f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember)
			d, err := f.s.Domains.Add(f.a, "www.shop.org", store.ChallengeHTTP)
			if err != nil {
				t.Fatal(err)
			}
			_, value := domains.Record(d)
			f.s.Domains.LookupTXT = func(context.Context, string) ([]string, error) {
				if lose != nil {
					lose(f, t)
				}
				return []string{value}, nil
			}
			var code int
			if name == "revoked token" {
				code = f.req(t, "POST", domainsPath+"/www.shop.org/verify", f.tokA, "").Code
			} else {
				code = b.do(t, "POST", domainsPath+"/www.shop.org/verify", "").Code
			}
			if want := lose == nil; (code == 200) != want || (!want && code != 403) || f.d.Router.Has("www.shop.org") != want {
				t.Fatalf("%d, routed %t", code, f.d.Router.Has("www.shop.org"))
			}
		})
	}
}

func TestNetworkAPI(t *testing.T) {
	f := setup(t)
	f.s.Network = Network{Mode: "internal", BaseDomain: "example.test", GitHub: "poll"}
	if w := f.req(t, "GET", "/api/network", f.tokB, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"mode":"internal"`) {
		t.Fatalf("any team reads the mode: %d %s", w.Code, w.Body)
	}
	none, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"deploys:read"}})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "GET", "/api/network", none, ""); w.Code != 403 {
		t.Fatalf("without projects:read: %d", w.Code)
	}
	if w := f.req(t, "GET", "/api/network", "", ""); w.Code != 401 {
		t.Fatalf("without a token: %d", w.Code)
	}
	// Any signed in user sees the version. A token never does.
	f.s.Network.Version = "v1.2.3"
	f.setupOwner(t)
	for _, role := range []string{store.RoleOwner, store.RoleMember} {
		b := f.user(t, "net-"+role+"@example.test", f.teamB, role)
		if w := b.want(t, 200, "GET", "/api/network", ""); !strings.Contains(w.Body.String(), `"version":"v1.2.3"`) {
			t.Errorf("%s: %s", role, w.Body)
		}
	}
	for _, tok := range []string{f.tokA, f.tokB, none, ""} {
		if w := f.req(t, "GET", "/api/network", tok, ""); strings.Contains(w.Body.String(), "v1.2.3") {
			t.Errorf("a token or nobody sees the version: %s", w.Body)
		}
	}
}

// The egress state is for signed in users, how to repair it for the box
// owner, and neither for any other token or for nobody.
func TestNetworkEgressVisibility(t *testing.T) {
	f := setup(t)
	boss := f.setupOwner(t)
	if w := boss.want(t, 200, "GET", "/api/network", ""); !strings.Contains(w.Body.String(), `"egress":"off"`) {
		t.Fatalf("no egress check: %s", w.Body)
	}
	f.s.Egress = func() (string, string) { return "failing", "run this" }
	noAdmin, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"projects:read"}})
	if err != nil {
		t.Fatal(err)
	}
	const state, repair = `"egress":"failing"`, `"egressError":"run this"`
	check := func(who, body string, wantState, wantRepair bool) {
		t.Helper()
		if strings.Contains(body, state) != wantState || strings.Contains(body, repair) != wantRepair || (!wantState && strings.Contains(body, "egress")) {
			t.Errorf("%s: %s", who, body)
		}
	}
	check("box owner", boss.want(t, 200, "GET", "/api/network", "").Body.String(), true, true)
	for _, u := range []struct{ team, role string }{{store.DefaultTeam, store.RoleMember}, {f.teamB, store.RoleOwner}, {f.teamB, store.RoleMember}} {
		b := f.user(t, "egress-"+u.team+"-"+u.role+"@example.test", u.team, u.role)
		check(u.role+" of "+u.team, b.want(t, 200, "GET", "/api/network", "").Body.String(), true, false)
	}
	for who, c := range map[string]struct {
		tok  string
		code int
		all  bool
	}{
		"box owner's token":         {f.tokA, 200, true},
		"another team's token":      {f.tokB, 200, false},
		"project scoped token":      {f.tokScop, 200, false},
		"token without admin right": {noAdmin, 200, false},
		"nobody":                    {"", 401, false},
	} {
		w := f.req(t, "GET", "/api/network", c.tok, "")
		if w.Code != c.code {
			t.Errorf("%s: %d", who, w.Code)
		}
		check(who, w.Body.String(), c.all, c.all)
	}
}

func TestDomainStatusAPI(t *testing.T) {
	f := setup(t)
	f.setupOwner(t)
	member := f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember)
	other := f.user(t, "b@example.test", f.teamB, store.RoleOwner)
	d, err := f.s.Domains.Add(f.a, "www.shop.org", store.ChallengeHTTP)
	if err != nil {
		t.Fatal(err)
	}
	const path = domainsPath + "/www.shop.org/status"
	if w := member.want(t, 200, "GET", path, ""); !strings.Contains(w.Body.String(), `"record":"missing"`) {
		t.Fatalf("pending: %s", w.Body)
	}
	if err := f.st.VerifyDomain(f.a.ID, d.Host); err != nil {
		t.Fatal(err)
	}
	if w := f.req(t, "GET", path, f.tokScop, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"address":"here","addresses":["203.0.113.7"],"certificate":"off"`) {
		t.Fatalf("verified: %d %s", w.Code, w.Body)
	}
	other.want(t, 404, "GET", path, "")
	none, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"deploys:read"}})
	if err != nil {
		t.Fatal(err)
	}
	elsewhere, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, ProjectID: f.a2.ID, Actions: AllActions()})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		tok  string
		want int
	}{"another team": {f.tokB, 404}, "another project": {elsewhere, 404}, "no action": {none, 403}, "nobody": {"", 401}} {
		if w := f.req(t, "GET", path, tc.tok, ""); w.Code != tc.want {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if w := f.req(t, "GET", "/api/projects/alpha2/domains/www.shop.org/status", f.tokA, ""); w.Code != 404 {
		t.Errorf("through a project that does not hold it: %d", w.Code)
	}
}

// Whether the disk is low is for signed in users, how low and what to do about
// it for the box owner.
func TestNetworkDiskVisibility(t *testing.T) {
	f := setup(t)
	boss := f.setupOwner(t)
	if w := boss.want(t, 200, "GET", "/api/network", ""); strings.Contains(w.Body.String(), "disk") {
		t.Fatalf("not measured: %s", w.Body)
	}
	low := deploy.DiskStatus{Low: true, Free: 0, Floor: 5 << 30, Detail: "make room"}
	f.s.Disk = func() (deploy.DiskStatus, bool) { return low, true }
	const state = `"disk":"low"`
	numbers := []string{`"diskFreeBytes":0`, `"diskFloorBytes":5368709120`, `"diskError":"make room"`}
	check := func(who, body string, all bool) {
		t.Helper()
		if !strings.Contains(body, state) || strings.Contains(body, "diskF") != all || strings.Contains(body, "make room") != all {
			t.Errorf("%s: %s", who, body)
		}
		for _, n := range numbers {
			if strings.Contains(body, n) != all {
				t.Errorf("%s: %s", who, body)
			}
		}
	}
	check("box owner", boss.want(t, 200, "GET", "/api/network", "").Body.String(), true)
	check("box owner's token", f.req(t, "GET", "/api/network", f.tokA, "").Body.String(), true)
	for _, u := range []struct{ team, role string }{{store.DefaultTeam, store.RoleMember}, {f.teamB, store.RoleOwner}, {f.teamB, store.RoleMember}} {
		b := f.user(t, "disk-"+u.team+"-"+u.role+"@example.test", u.team, u.role)
		check(u.role+" of "+u.team, b.want(t, 200, "GET", "/api/network", "").Body.String(), false)
	}
	for _, tok := range []string{f.tokB, f.tokScop, ""} {
		if w := f.req(t, "GET", "/api/network", tok, ""); strings.Contains(w.Body.String(), "disk") {
			t.Errorf("another token: %s", w.Body)
		}
	}
	low = deploy.DiskStatus{Low: true, Unknown: true, Floor: 5 << 30, Detail: "cannot read"}
	if w := boss.want(t, 200, "GET", "/api/network", ""); strings.Contains(w.Body.String(), "diskFreeBytes") || !strings.Contains(w.Body.String(), "cannot read") {
		t.Errorf("an unreadable disk has a number: %s", w.Body)
	}
	low = deploy.DiskStatus{Free: 9 << 30, Floor: 5 << 30}
	if w := boss.want(t, 200, "GET", "/api/network", ""); !strings.Contains(w.Body.String(), `"disk":"ok"`) || strings.Contains(w.Body.String(), "diskError") {
		t.Errorf("enough: %s", w.Body)
	}
}
