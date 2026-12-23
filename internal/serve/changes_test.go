package serve

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/store"
)

// An update and a changed flag are each one entry, a plain restart none.
func TestServerChangesAreAudited(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	key := make([]byte, 32)
	entries := func(o Options) string {
		t.Helper()
		before, err := st.ListAudit(store.DefaultTeam, 100)
		if err != nil {
			t.Fatal(err)
		}
		if err := auditServer(st, key, o.running()); err != nil {
			t.Fatal(err)
		}
		all, err := st.ListAudit(store.DefaultTeam, 100)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range all[:len(all)-len(before)] { // newest first
			if e.Actor != "local" || e.IP != "local" {
				t.Fatalf("%+v", e)
			}
			out = append(out, e.Action+" "+e.Target)
		}
		return strings.Join(out, "; ")
	}
	o := Options{Version: "v1.0.0", BaseDomain: "example.test", Email: "a@example.test"}
	if got := entries(o); !strings.Contains(got, `server:update version="v1.0.0" previous=""`) || !strings.Contains(got, `base-domain="example.test"`) {
		t.Fatalf("first start: %s", got)
	}
	if got := entries(o); got != "" {
		t.Fatalf("a restart: %s", got)
	}
	o.Version = "v1.1.0"
	if got := entries(o); got != `server:update version="v1.1.0" previous="v1.0.0"` {
		t.Fatalf("an update: %s", got)
	}
	o.Email = "b@example.test"
	if got := entries(o); got != `server:settings email="b@example.test"` {
		t.Fatalf("the address certificates are asked for with: %s", got)
	}
	o.AllowRootful = true
	if got := entries(o); got != `server:settings allow-rootful="true"` {
		t.Fatalf("a flag: %s", got)
	}
	o.RemoveUnknown = true
	if got := entries(o); got != `server:settings remove-unknown-containers="true"` {
		t.Fatalf("leave to remove containers: %s", got)
	}
}
