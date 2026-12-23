package store

import "testing"

func TestOwned(t *testing.T) {
	s, _ := open(t)
	p, err := s.CreateProject(Project{TeamID: DefaultTeam, Name: "d-0123456789abcdef01234567", RepoURL: "https://example.com/a.git"})
	require(t, err == nil, "project: %v", err)
	d, err := s.CreateDeploy(Deploy{ProjectID: p.ID, Ref: "main", Status: "live"})
	require(t, err == nil, "deploy: %v", err)
	const gone = "_0123456789abcdef01234567"
	for name, want := range map[string]bool{
		"hanrel-" + p.Name + "-" + d.ID:             true,
		"hanrel-" + p.Name + "-" + d.ID + "-seed":   true,
		"hanrel-disk-" + d.ServiceID:                true,
		"hanrel-disk-" + d.ServiceID + "-pv" + gone: false,
		"hanrel-disk-s" + gone + "-" + d.ServiceID:  false,
		"hanrel-bkp-" + p.ID + "-state":             true,
		"hanrel-bk-default":                         true,
		"hanrel-x-d" + gone:                         false,
		"hanrel-x-r" + gone:                         false,
		"hanrel-db" + gone + "-0a1b2c3d":            false,
		"hanrel-pd" + gone:                          false,
		"hanrel-ps" + gone:                          false,
		"hanrel-bk-tm" + gone + "-state":            false,
	} {
		got, err := s.Owned(name)
		require(t, err == nil && got == want, "%s: %v %v, want %v", name, got, err, want)
	}
}
