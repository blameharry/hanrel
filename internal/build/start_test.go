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
		"not at the start":    {none, info("python"), map[string]string{"requirements.txt": "uvicorn", "a.py": "x = 1; app = FastAPI()\nif x == FastAPI():\n  app = FastAPI()\n"}, 3000, "such as: python main.py"},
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

// pythonRepo has copies files of size bytes without an app, and an app in a
// file that sorts after them.
func pythonRepo(t *testing.T, copies, size int) string {
	t.Helper()
	src := writeTree(t, map[string]string{"requirements.txt": "uvicorn", "big": strings.Repeat("#", size), "z.py": "app = FastAPI()\n"})
	for i := range copies {
		if err := os.Link(filepath.Join(src, "big"), filepath.Join(src, "m"+strconv.Itoa(i)+".py")); err != nil {
			t.Fatal(err)
		}
	}
	return src
}

// The app is found if it is in the last file the limits allow, and not in the next.
func TestFastAPILimits(t *testing.T) {
	const full = maxPythonBytes / maxPythonFile
	for name, tc := range map[string]struct {
		copies, size int
		found        bool
	}{
		"last file":            {maxPythonFiles - 1, 10, true},
		"one file too many":    {maxPythonFiles, 10, false},
		"last bytes":           {full - 1, maxPythonFile, true},
		"too many bytes":       {full, maxPythonFile, false},
		"larger, not read":     {full, maxPythonFile + 1, true},
		"too many of anything": {maxPythonScan, 10, false},
	} {
		if file, _, err := fastAPI(t.Context(), pythonRepo(t, tc.copies, tc.size)); err != nil || (file == "z.py") != tc.found {
			t.Errorf("%s: found %q, %v", name, file, err)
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
	src := pythonRepo(t, 10, 100)
	ctx := &endsAfter{t.Context(), 5} // in the middle of the files
	if err := needsStart(ctx, []byte("{}"), []byte(`{"detectedProviders":["python"]}`), src, 3000); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled build: %v", err)
	}
}
