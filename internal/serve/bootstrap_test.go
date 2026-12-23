package serve

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/api"
	"github.com/blameharry/hanrel/internal/store"
)

// A token is created only when no valid one is left (or with force), is
// audited, and its plaintext is nowhere under the data directory.
func TestBootstrapToken(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := BootstrapToken(dir, false); err == nil || !strings.Contains(err.Error(), "no hanrel database") {
		t.Fatalf("without a database = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "hanrel.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed bootstrap created a database: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "hanrel.db")) // stays open, like a running serve
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	first, saved, err := BootstrapToken(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := st.AuthToken(first)
	if err != nil || tok.ID != saved.ID || tok.TeamID != store.DefaultTeam || len(tok.Actions) != len(api.AllActions()) {
		t.Fatalf("first token = %+v, %v", tok, err)
	}
	if days := time.Until(tok.ExpiresAt).Hours() / 24; days < 89 || days > 90 {
		t.Fatalf("expires in %.1f days", days)
	}
	es, err := st.ListAudit(store.DefaultTeam, 10)
	if err != nil || len(es) != 1 || es[0].Action != "tokens:bootstrap" || es[0].Target != tok.ID {
		t.Fatalf("audit = %+v, %v", es, err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, f := range files {
		b, err := os.ReadFile(f) //nolint:gosec // G304: the test's own TempDir
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), first) {
			t.Fatalf("%s holds the plaintext token", f)
		}
	}

	if _, _, err := BootstrapToken(dir, false); !errors.Is(err, ErrTokenExists) {
		t.Fatalf("second bootstrap = %v, want ErrTokenExists", err)
	}
	forced, _, err := BootstrapToken(dir, true)
	if err != nil || forced == first {
		t.Fatalf("forced = %q, %v", forced, err)
	}
	for _, p := range []string{first, forced} {
		tok, err := st.AuthToken(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.RevokeToken(store.DefaultTeam, "", tok.ID); err != nil {
			t.Fatal(err)
		}
	}
	if next, _, err := BootstrapToken(dir, false); err != nil || next == first {
		t.Fatalf("no recovery token once every token is revoked: %v", err)
	}
}

// The installer stores the DNS token before the first start; serve then
// finds it, and the master key it was sealed under.
func TestSetDNSOffline(t *testing.T) {
	const token = "cf-token-1234567890abcdef"
	dir := filepath.Join(t.TempDir(), "data")
	if err := SetDNS(dir, "cloudflare", "short"); err == nil || strings.Contains(err.Error(), "short") {
		t.Fatalf("bad token = %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a refused token left a data directory behind")
	}
	for range 2 { // a second run replaces it
		if err := SetDNS(dir, "cloudflare", token); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.Open(filepath.Join(dir, "hanrel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	key, err := loadKey(st, filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	if p, got, err := dnsProvider(st, key); err != nil || p == nil || got != token {
		t.Fatalf("serve reads %q, %v", got, err)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("data dir: %v %v", fi.Mode(), err)
	}
}

// Root (or anybody else) never leaves files in the data directory that serve
// cannot open.
func TestCheckCreator(t *testing.T) {
	dir, me := t.TempDir(), os.Geteuid()
	if err := checkCreator(dir, me); err != nil {
		t.Fatalf("owner refused: %v", err)
	}
	if checkCreator(dir, me+1) == nil {
		t.Fatal("another user may create the database in my directory")
	}
	missing := filepath.Join(dir, "data")
	if checkCreator(missing, 0) == nil {
		t.Fatal("root may create the data directory")
	}
	if err := checkCreator(missing, 1000); err != nil {
		t.Fatalf("a normal user may not create its data directory: %v", err)
	}
}
