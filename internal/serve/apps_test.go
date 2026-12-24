package serve

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/deploy/deploytest"
	"github.com/blameharry/hanrel/internal/proxy"
	"github.com/blameharry/hanrel/internal/store"
)

// An update goes back if apps answered before it and none does after it, and
// for no other reason of theirs.
func TestAppsAfterUpdate(t *testing.T) {
	const a, b = "hanrel-a-", "hanrel-b-"
	was := appsStay
	appsStay = 200 * time.Millisecond
	defer func() { appsStay = was }()
	for _, tc := range []struct {
		name          string
		before, after []string // whose apps do not answer
		unknown       bool     // the version before kept no record
		gone          bool     // the containers are gone after the update, not only sick
		soon          bool     // they die a moment after they are back
		err, log      string
	}{
		{name: "all answer"},
		{name: "none does", after: []string{a, b}, err: "after the update none of the apps that answered before it does: a, b"},
		{name: "their containers are gone", after: []string{a, b}, gone: true, err: "none of the apps that answered before it does: a, b"},
		{name: "they die at once", soon: true, err: "none of the apps that answered before it does: a, b"},
		{name: "one does", after: []string{b}, log: "after the update 1 of the 2 apps that answered before it do not: b"},
		{name: "one was broken before", before: []string{a}, after: []string{a}},
		{name: "the other one breaks too", before: []string{a}, after: []string{a, b}, err: "none of the apps that answered before it does: b"},
		{name: "all were broken before", before: []string{a, b}, after: []string{a, b}},
		{name: "no record", after: []string{a, b}, unknown: true, log: "after the update these apps do not answer, and whether they did before it is not known: a, b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			st, err := store.Open(filepath.Join(dir, "hanrel.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			r := &deploytest.Runner{}
			defer r.Close()
			key := make([]byte, 32)
			d := &deploy.Deployer{Store: st, Builder: &deploytest.Builder{}, Runner: r, Router: proxy.NewRouter(), Key: key, BaseDomain: "example.test", DataDir: dir}
			for _, name := range []string{"a", "b"} {
				p, err := st.CreateProject(store.Project{TeamID: store.DefaultTeam, Name: name, RepoURL: "https://example.com/x.git"})
				if err == nil {
					_, err = d.Deploy(context.Background(), p.ID, "main")
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			broken := func(prefixes []string) {
				r.SetHealth(func(_ context.Context, name string) error {
					for _, p := range prefixes {
						if strings.HasPrefix(name, p) {
							return errors.New("answered with status 500")
						}
					}
					return nil
				})
			}
			broken(tc.before)
			if !tc.unknown {
				if err := recordAnswering(st, key, d); err != nil {
					t.Fatal(err)
				}
			}
			broken(tc.after)
			if tc.gone {
				for _, id := range r.Running() {
					r.Kill(id)
				}
			}
			if tc.soon {
				defer time.AfterFunc(appsStay/4, func() {
					for _, id := range r.Running() {
						r.Kill(id)
					}
				}).Stop()
			}
			var log bytes.Buffer
			logger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			err = appsAfterUpdate(context.Background(), st, key, d)
			slog.SetDefault(logger)
			if (err == nil) != (tc.err == "") || (err != nil && !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("error %v, want %q", err, tc.err)
			}
			if !strings.Contains(log.String(), tc.log) || (tc.log == "" && strings.Contains(log.String(), "after the update")) {
				t.Errorf("log %q, want %q", log.String(), tc.log)
			}
		})
	}
}
