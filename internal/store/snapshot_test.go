package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A snapshot taken while another connection has the database open holds what
// only the WAL has so far, stands alone, and never overwrites a file.
func TestSnapshot(t *testing.T) {
	dir := t.TempDir()
	db, snap := filepath.Join(dir, "hanrel.db"), filepath.Join(dir, "snap.db")
	s, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.CreateProject(Project{TeamID: DefaultTeam, Name: "alpha", RepoURL: "https://example.com/x.git"}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(db + "-wal"); err != nil || fi.Size() == 0 {
		t.Fatalf("the test needs a WAL: %v", err)
	}
	if err := s.Snapshot(snap); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(snap); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("snapshot: %v %v", fi, err)
	}
	if _, err := os.Stat(snap + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the snapshot has a WAL: %v", err)
	}
	before, err := os.ReadFile(snap) //nolint:gosec // G304: the test's own TempDir
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Snapshot(snap); !errors.Is(err, os.ErrExist) {
		t.Fatalf("a second snapshot to the same file = %v", err)
	}
	if after, _ := os.ReadFile(snap); string(after) != string(before) { //nolint:gosec // G304: the test's own TempDir
		t.Fatal("the existing file was changed")
	}
	c, err := Open(snap)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := c.GetProject(DefaultTeam, "alpha"); err != nil {
		t.Fatalf("the snapshot lacks the project: %v", err)
	}
}
