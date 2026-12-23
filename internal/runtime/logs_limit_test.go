package runtime

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every container this package creates has the log limit.
func TestEveryContainerLimitsItsLog(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f) //nolint:gosec // G304: this package's own files
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`container\.HostConfig\{\s*(\S*)\s*(\S*)`).FindAllStringSubmatch(string(b), -1) {
			if n++; m[1] != "LogConfig:" || m[2] != "logLimit()," {
				t.Errorf("%s: a HostConfig without LogConfig: logLimit() first", f)
			}
		}
	}
	if n < 6 {
		t.Fatalf("found %d HostConfigs", n)
	}
}
