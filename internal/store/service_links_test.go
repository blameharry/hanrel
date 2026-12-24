package store

import (
	"errors"
	"testing"

	"github.com/blameharry/hanrel/internal/validate"
)

// A link the API made and hanrel.yaml repeats is the API's again when the line
// goes; one the file changed, or made, goes with its line.
func TestRepeatedServiceLink(t *testing.T) {
	s, _ := open(t)
	p, err := s.CreateProject(Project{TeamID: DefaultTeam, Name: "shop", RepoURL: "https://example.com/x.git"})
	require(t, err == nil, "project: %v", err)
	_, made, err := s.CreateToken(Token{TeamID: DefaultTeam})
	require(t, err == nil, "token: %v", err)
	by := Actor{TokenID: made.ID, TeamID: made.TeamID, Role: RoleOwner}
	web, err := s.PrimaryService(p.ID)
	require(t, err == nil, "web: %v", err)
	api, err := s.CreateService(Service{ProjectID: p.ID, Name: "api", Type: TypeWeb})
	require(t, err == nil, "api: %v", err)
	db := DeclaredDatabase{Name: "main", Engine: Redis, Password: []byte("x")}
	apply := func(d Declared) error {
		d.Name, d.Type = "web", TypeWeb
		_, _, err := s.ApplyBlueprint(p.ID, "c1", []Declared{d, {Name: "api", Type: TypeWeb}}, nil, db)
		return err
	}
	file := func(property string) Declared {
		return Declared{ServiceLinks: map[string]DeclaredServiceLink{"API": {"api", property}, "FILE": {"api", "url"}}}
	}
	links := func(n int, property string, managed bool) {
		t.Helper()
		got, err := s.ServiceAddresses(web.ID)
		require(t, err == nil && len(got) == n, "links: %+v %v", got, err)
		require(t, n == 0 || got[0].Key == "API" && got[0].Property == property && got[0].Managed == managed, "links: %+v", got)
	}
	require(t, s.SetServiceLink(by, web, api, "API", "url") == nil, "link")
	require(t, apply(file("url")) == nil, "repeated")
	links(2, "url", true)
	require(t, apply(file("url")) == nil, "and again")
	require(t, errors.Is(apply(Declared{Links: map[string]DeclaredLink{"API": {"main", "url"}}}), validate.ErrInvalid), "the API's key taken for a database")
	require(t, apply(Declared{}) == nil, "the lines go")
	links(1, "url", false)
	require(t, errors.Is(apply(file("host")), validate.ErrInvalid), "over another link of the API's")
	require(t, apply(file("url")) == nil && apply(file("host")) == nil, "repeated, then changed")
	links(2, "host", true)
	require(t, apply(Declared{}) == nil, "the changed line goes")
	links(0, "", false)
}
