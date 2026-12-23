package serve

import (
	"strings"
	"testing"
)

func TestLockDataDir(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lockDataDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), Options{DataDir: dir, BaseDomain: "localtest"}); err == nil || !strings.Contains(err.Error(), "another hanrel serve is running") {
		t.Fatalf("a second serve: %v", err)
	}
	if other, err := lockDataDir(t.TempDir()); err != nil {
		t.Fatalf("another directory: %v", err)
	} else {
		other()
	}
	unlock()
	again, err := lockDataDir(dir)
	if err != nil {
		t.Fatalf("after the first ended: %v", err)
	}
	again()
}
