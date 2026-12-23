package build

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/runtime"
)

// raceError is from a real run (CI, docker 28), as buildx ends with it.
const raceError = `failed to prepare extraction snapshot "extract-660212292-Ixk0 sha256:81e850765017901c142c058a958dd3946ea8231fb82d50ae37699235e53d631d": parent snapshot sha256:0340c7f2eb2b2aed372a46d0635e93befa27741bce6c261d6f489b92c4d7f868 does not exist: not found`

// cutToTail makes the id in raceError so long that the kept end of the output
// starts exactly with the line, though the line began long before.
func cutToTail() string {
	s := "ERROR: failed to solve: " + raceError
	return strings.Replace(s, "extract-", "extract-"+strings.Repeat("y", 4<<10-len(s)-1), 1) // 1 for the newline
}

// A build that fails only because a layer was collected while its image was
// unpacked runs once more, and never for anything else: not for a step that
// prints that error, and not twice.
func TestBuildxUnpackRace(t *testing.T) {
	for name, tc := range map[string]struct {
		output string
		fails  int // how many runs fail
		runs   int
		ok     bool
	}{
		"once":              {"#24 ERROR: " + raceError + "\nERROR: failed to build: failed to solve: " + raceError, 1, 2, true},
		"again and again":   {"ERROR: failed to solve: " + raceError, 9, 2, false},
		"another error":     {"ERROR: failed to solve: process \"/bin/sh -c false\" did not complete successfully: exit code: 1", 9, 1, false},
		"printed by a step": {"#7 0.123 ERROR: " + raceError + "\nERROR: failed to solve: exit code: 1", 9, 1, false},
		// buildx ends with the command of the step that failed, as the repo wrote it.
		"quoted by buildx":     {"ERROR: failed to build: failed to solve: process \"/bin/sh -c echo '" + raceError + "'; false\" did not complete successfully: exit code: 1", 9, 1, false},
		"quoted at the end":    {"ERROR: failed to build: failed to solve: process \"/bin/sh -c false\" did not complete successfully: " + raceError, 9, 1, false},
		"not the last line":    {"ERROR: failed to solve: " + raceError + "\nERROR: failed to solve: exit code: 1", 9, 1, false},
		"cut to look like it":  {"ERROR: failed to solve: process \"" + strings.Repeat("x", 5000) + cutToTail(), 9, 1, false},
		"long log before that": {strings.Repeat("#5 0.1 line\n", 2000) + "ERROR: failed to solve: " + raceError, 1, 2, true},
	} {
		dir := t.TempDir()
		out, count := filepath.Join(dir, "out"), filepath.Join(dir, "count")
		if err := os.WriteFile(out, []byte(tc.output+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\necho x >> '" + count + "'\n[ $(wc -l < '" + count + "') -gt " + strconv.Itoa(tc.fails) + " ] && exit 0\ncat '" + out + "' >&2\nexit 1\n"
		if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o700); err != nil { //nolint:gosec // G306: the test runs it
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
		var log bytes.Buffer
		err := buildx(context.Background(), &log, os.Environ(), []string{"buildx", "build"})
		runs, _ := os.ReadFile(count) //nolint:gosec // G304: the test's own file
		if n := strings.Count(string(runs), "x"); n != tc.runs || (err == nil) != tc.ok {
			t.Errorf("%s: %d runs, want %d; err %v", name, n, tc.runs, err)
		}
		if twice := name == "again and again"; errors.Is(err, runtime.ErrUnpackRace) != twice {
			t.Errorf("%s: %v", name, err)
		}
		if again := strings.Contains(log.String(), "exporting it again"); again != (tc.runs == 2) {
			t.Errorf("%s: the log says it ran again: %v", name, again)
		}
	}
}
