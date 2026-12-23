package api

import (
	"context"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/store"
)

// Volumes no row has can be of any team: only the box owner sees them, and
// only if they still are one when Docker has answered.
func TestLeftoversAuthz(t *testing.T) {
	f := setup(t)
	boss := f.setupOwner(t)
	meanwhile := func() {}
	f.s.Leftovers = func(context.Context) ([]Leftover, error) {
		meanwhile()
		return []Leftover{{Volume: "hanrel-disk-s_1", Project: "secretproject"}}, nil
	}
	if w := boss.want(t, 200, "GET", "/api/leftovers", ""); !strings.Contains(w.Body.String(), "secretproject") {
		t.Fatalf("box owner: %s", w.Body)
	}
	if w := f.req(t, "GET", "/api/leftovers", f.tokA, ""); w.Code != 200 {
		t.Errorf("box owner's token: %d", w.Code)
	}
	noAdmin, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"projects:read"}})
	if err != nil {
		t.Fatal(err)
	}
	for who, c := range map[string]struct {
		tok  string
		code int
	}{"another team's": {f.tokB, 404}, "project scoped": {f.tokScop, 404}, "without settings:admin": {noAdmin, 403}, "none": {"", 401}} {
		if w := f.req(t, "GET", "/api/leftovers", c.tok, ""); w.Code != c.code || strings.Contains(w.Body.String(), "secretproject") {
			t.Errorf("token %s: %d %s", who, w.Code, w.Body)
		}
	}
	for _, u := range []struct{ team, role string }{{store.DefaultTeam, store.RoleMember}, {f.teamB, store.RoleOwner}, {f.teamB, store.RoleMember}} {
		b := f.user(t, "left-"+u.team+"-"+u.role+"@example.test", u.team, u.role)
		if w := b.do(t, "GET", "/api/leftovers", ""); (w.Code != 403 && w.Code != 404) || strings.Contains(w.Body.String(), "secretproject") {
			t.Errorf("%s of %s: %d %s", u.role, u.team, w.Code, w.Body)
		}
	}
	late := f.user(t, "late@example.test", store.DefaultTeam, store.RoleOwner)
	meanwhile = func() { f.sql(t, `UPDATE memberships SET role = 'member' WHERE user_id = 'u_late@example.test'`) }
	if w := late.do(t, "GET", "/api/leftovers", ""); w.Code != 403 || strings.Contains(w.Body.String(), "secretproject") {
		t.Errorf("demoted while Docker answered: %d %s", w.Code, w.Body)
	}
}
