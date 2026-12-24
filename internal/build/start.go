package build

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// startExamples is a command as people write it, by Railpack's provider.
var startExamples = map[string]struct{ language, command string }{
	"python": {"Python", "python main.py"},
	"node":   {"Node.js", "node server.js"},
	"ruby":   {"Ruby", "bundle exec ruby app.rb"},
	"deno":   {"Deno", "deno run --allow-all main.ts"},
	"java":   {"Java", "java -jar target/app.jar"},
	"Dotnet": {".NET", "./out/App"},
}

// needsStart returns an error if Railpack's plan says nothing about how to
// start the app: its image would run a shell, which ends at once. info is
// Railpack's info.json, port where the app has to listen, 0 for nowhere.
func needsStart(ctx context.Context, plan, info []byte, src string, port int) error {
	var p struct{ Deploy struct{ StartCommand string } }
	if err := json.Unmarshal(plan, &p); err != nil {
		return fmt.Errorf("railpack plan: %w", err)
	}
	if strings.TrimSpace(p.Deploy.StartCommand) != "" {
		return nil
	}
	var i struct{ DetectedProviders []string }
	_ = json.Unmarshal(info, &i) // no language is named then
	kind, example := "app", "./start.sh"
	for _, name := range i.DetectedProviders {
		if e, ok := startExamples[name]; ok {
			kind, example = e.language+" app", e.command
		}
	}
	msg := "no start command found for this " + kind + ". Set the service's command, "
	if port == 0 {
		return fmt.Errorf("%ssuch as: %s", msg, example)
	}
	if slices.Contains(i.DetectedProviders, "python") {
		file, app, err := fastAPI(ctx, src)
		if err != nil {
			return err
		}
		if file != "" {
			return fmt.Errorf("%sfor example this one, since %s has a FastAPI app: uvicorn %s --host 0.0.0.0 --port %d", msg, file, app, port)
		}
	}
	return fmt.Errorf("%ssuch as: %s (the app has to listen on 0.0.0.0, port %d)", msg, example, port)
}

var (
	// fastAPIRe is what comes before "FastAPI(" on the line that makes an app.
	fastAPIRe    = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]{0,60})[ \t]*(?::[^=]{1,60})?=[ \t]*(?:fastapi\.)?$`)
	pythonPathRe = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]{0,60}/){0,5}[A-Za-z_][A-Za-z0-9_]{0,60}\.py$`)
)

const (
	maxPythonScan  = 5000 // entries looked at
	maxPythonFiles = 200  // files read
	maxPythonBytes = 4 << 20
	maxPythonFile  = 256 << 10 // a larger one is not read
)

// fastAPI finds the first file below src that makes a FastAPI app, and the
// app's name for uvicorn, such as "app.main:app". Both are "" if there is none,
// if the limits come first, or if the repo does not install uvicorn. src is
// attacker controlled: symlinks are not followed, and a name that is not a plain
// Python one is no match. The only error is that of ctx, looked at between files.
func fastAPI(ctx context.Context, src string) (file, app string, err error) {
	installs := func(name string) bool {
		data, _, _ := readCapped(src, name, maxPythonFile)
		return bytes.Contains(data, []byte("uvicorn")) || bytes.Contains(data, []byte("fastapi[standard]"))
	}
	if !anyOf(installs, []string{"requirements.txt", "pyproject.toml", "Pipfile"}) {
		return "", "", nil
	}
	entries, files, left := 0, 0, int64(maxPythonBytes)
	err = filepath.WalkDir(src, func(p string, e fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if err != nil {
			return nil //nolint:nilerr // only a hint: what cannot be read has none
		}
		if entries++; entries > maxPythonScan {
			return fs.SkipAll
		}
		name := e.Name()
		if e.IsDir() {
			if p != src && (strings.HasPrefix(name, ".") || slices.Contains([]string{"node_modules", "venv", "env", "tests", "test", "docs", "examples"}, name)) {
				return fs.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(src, p)
		if rel = filepath.ToSlash(rel); err != nil || !pythonPathRe.MatchString(rel) {
			return nil //nolint:nilerr // as above
		}
		if files++; files > maxPythonFiles {
			return fs.SkipAll
		}
		data, _, _ := readCapped(filepath.Dir(p), name, maxPythonFile)
		if left -= int64(len(data)); left < 0 {
			return fs.SkipAll
		}
		for line := range bytes.Lines(data) {
			// The pattern is slow on what nearly matches: it only sees short pieces.
			before, _, ok := bytes.Cut(line, []byte("FastAPI("))
			if !ok || len(before) > 200 {
				continue
			}
			if m := fastAPIRe.FindSubmatch(before); m != nil {
				file, app = rel, strings.ReplaceAll(strings.TrimSuffix(strings.TrimSuffix(rel, ".py"), "/__init__"), "/", ".")+":"+string(m[1])
				return fs.SkipAll
			}
		}
		return nil
	})
	return file, app, err
}
