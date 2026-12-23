package build

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// functionRe matches the file names under api/ that become a function. The
// build step (templates/functions-build.mjs) has the same rule and the final
// word; here it only decides whether the repo has any.
var functionRe = regexp.MustCompile(`^[^_.].*\.[cm]?[jt]sx?$`)

// maxFunctionScan bounds the walk of a hostile api/ directory.
const maxFunctionScan = 10000

// withFunctions turns d into KindFunctions when the checkout at dir has
// Vercel style functions under api/ and nothing else in it would serve them:
// it is a static site, or has no server of its own.
func withFunctions(dir string, d Detected) (Detected, error) {
	if d.Kind != KindStatic && d.Kind != KindRailpack || !hasFunctions(filepath.Join(dir, "api")) {
		return d, nil
	}
	if d.Kind == KindStatic {
		d.Kind = KindFunctions
		return d, nil
	}
	for _, m := range nonStaticMarkers {
		if isRegular(dir, m) {
			return d, nil
		}
	}
	raw, ok, err := readCapped(dir, "package.json", maxPackageJSON)
	if err != nil || !ok {
		d.Kind = KindFunctions // api/ and nothing else
		return d, err
	}
	var pkg struct {
		Dependencies    map[string]json.RawMessage `json:"dependencies"`
		DevDependencies map[string]json.RawMessage `json:"devDependencies"`
		Scripts         map[string]json.RawMessage `json:"scripts"`
		Main            any                        `json:"main"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return d, nil // Detect parsed it, so it is a field that only this struct minds
	}
	main, _ := pkg.Main.(string)
	_, start := pkg.Scripts["start"]
	if start || anyRegular(dir, []string{"index.js", "index.mjs", "index.cjs", "index.ts", "server.js", "server.ts", "Procfile"}) ||
		(main != "" && isRegular(dir, filepath.Clean("/" + main)[1:])) {
		return d, nil // an app with its own server, whose api/ is just a directory
	}
	for _, dep := range railpackDeps {
		if pkg.Dependencies[dep] != nil || pkg.DevDependencies[dep] != nil {
			return d, nil
		}
	}
	_, d.HasBuildScript = pkg.Scripts["build"]
	d.Kind, d.Build = KindFunctions, d.HasBuildScript
	return d, nil
}

// hasFunctions reports whether api, not a symlink, has a function file.
// WalkDir does not follow symlinks.
func hasFunctions(api string) bool {
	if fi, err := os.Lstat(api); err != nil || !fi.IsDir() {
		return false
	}
	found, seen := false, 0
	_ = filepath.WalkDir(api, func(p string, e fs.DirEntry, err error) error {
		seen++
		name := e.Name()
		switch {
		case err != nil:
			return fs.SkipDir
		case seen > maxFunctionScan:
			return fs.SkipAll
		case e.IsDir() && p != api && (name == "node_modules" || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".")):
			return fs.SkipDir
		case e.Type().IsRegular() && functionRe.MatchString(name) && !strings.HasSuffix(strings.TrimSuffix(name, filepath.Ext(name)), ".d"):
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}
