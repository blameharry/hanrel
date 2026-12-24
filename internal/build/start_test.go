package build

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNeedsStart(t *testing.T) {
	const none = `{"deploy":{"base":{}}}`
	info := func(p string) string { return `{"detectedProviders":["` + p + `"]}` }
	fast := map[string]string{"requirements.txt": "fastapi\nuvicorn\n", "app/__init__.py": "", "app/main.py": "from fastapi import FastAPI\n\napp = FastAPI(title='x')\n"}
	with := func(name, body string) map[string]string {
		out := maps.Clone(fast)
		out[name] = body
		return out
	}
	for name, tc := range map[string]struct {
		plan, info string
		files      map[string]string
		port       int
		want       string // "" is no error
	}{
		"planned":             {`{"deploy":{"startCommand":"python main.py"}}`, info("python"), fast, 3000, ""},
		"planned, folded":     {`{"Deploy":{"StartCommand":"x"}}`, info("python"), fast, 3000, ""},
		"FastAPI":             {none, info("python"), fast, 3000, "no start command found for this Python app. Set the service's command, for example this one, since app/main.py has a FastAPI app: uvicorn app.main:app --host 0.0.0.0 --port 3000"},
		"typed, in a package": {none, info("python"), map[string]string{"pyproject.toml": `dependencies = ["fastapi[standard]"]`, "api/__init__.py": "server: FastAPI = fastapi.FastAPI()\n"}, 8000, "no start command found for this Python app. Set the service's command, for example this one, since api/__init__.py has a FastAPI app: uvicorn api:server --host 0.0.0.0 --port 8000"},
		"no uvicorn":          {none, info("python"), with("requirements.txt", "fastapi\n"), 3000, "no start command found for this Python app. Set the service's command, such as: python main.py (the app has to listen on 0.0.0.0, port 3000)"},
		"one in a test":       {none, info("python"), with("tests/x.py", "app = FastAPI()\n"), 3000, "uvicorn app.main:app"},
		"odd file name":       {none, info("python"), map[string]string{"Pipfile": "uvicorn = '*'", "a b;c.py": "app = FastAPI()\n"}, 3000, "such as: python main.py"},
		"worker":              {none, info("python"), fast, 0, "no start command found for this Python app. Set the service's command, such as: python main.py"},
		"node":                {`{"deploy":{"startCommand":" "}}`, info("node"), nil, 3000, "this Node.js app. Set the service's command, such as: node server.js (the app"},
		"unknown":             {none, "", nil, 3000, "no start command found for this app. Set the service's command, such as: ./start.sh (the app"},
	} {
		err := needsStart(t.Context(), []byte(tc.plan), []byte(tc.info), writeTree(t, tc.files), tc.port)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) || tc.port == 0 && strings.Contains(err.Error(), "listen") {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// hostile is a repo of copies of one file that takes the pattern the longest of
// what was measured (15 MB/s), with an app in a file that sorts after them.
func hostile(t *testing.T, copies, size int) string {
	t.Helper()
	line := strings.Repeat("a", 60) + "\n"
	src := writeTree(t, map[string]string{"requirements.txt": "uvicorn", "big": strings.Repeat(line, size/len(line)), "z.py": "app = FastAPI()\n"})
	for i := range copies {
		if err := os.Link(filepath.Join(src, "big"), filepath.Join(src, "m"+strconv.Itoa(i)+".py")); err != nil {
			t.Fatal(err)
		}
	}
	return src
}

func TestFastAPILimits(t *testing.T) {
	for name, tc := range map[string]struct {
		copies, size int
		found        bool
	}{
		"few files":  {10, 100, true},
		"many files": {maxPythonFiles, 100, false},
		"many bytes": {maxPythonBytes/maxPythonFile + 1, maxPythonFile, false},
		"both":       {4900, maxPythonFile, false},
	} {
		src := hostile(t, tc.copies, tc.size)
		start := time.Now()
		file, _, err := fastAPI(t.Context(), src)
		if took := time.Since(start); err != nil || (file == "z.py") != tc.found || took > time.Second {
			t.Errorf("%s: found %q in %v, %v", name, file, took, err)
		}
	}
}

// endsAfter is a context that is cancelled once it was asked left times.
type endsAfter struct {
	context.Context
	left int
}

func (c *endsAfter) Err() error {
	if c.left--; c.left < 0 {
		return context.Canceled
	}
	return nil
}

func TestFastAPIStopsWithTheBuild(t *testing.T) {
	src := hostile(t, 10, 100)
	ctx := &endsAfter{t.Context(), 5} // in the middle of the files
	if err := needsStart(ctx, []byte("{}"), []byte(`{"detectedProviders":["python"]}`), src, 3000); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled build: %v", err)
	}
}
