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
func hasFunctions(api string) bool {
	found := false
	walkFunctions(api, func(string) bool {
		found = true
		return false
	})
	return found
}

// walkFunctions calls visit with each function file below api, as a "/"
// separated path relative to it, until visit returns false. api and everything
// in it that is a symlink is left out: WalkDir does not follow them.
func walkFunctions(api string, visit func(rel string) bool) {
	if fi, err := os.Lstat(api); err != nil || !fi.IsDir() {
		return
	}
	seen := 0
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
			rel, err := filepath.Rel(api, p)
			if err != nil || !visit(filepath.ToSlash(rel)) {
				return fs.SkipAll
			}
		}
		return nil
	})
}

// FunctionsLabel is the image label that lists an image's functions, for the
// dashboard: the build log does not have them when the build was cached.
const FunctionsLabel = "hanrel.functions"

// MaxFunctionsLabel bounds the label's value. It is one argument of docker, and
// Linux takes at most 128 KiB.
const MaxFunctionsLabel = 64 << 10

// Functions is what the label holds. Files is cut short if they do not fit.
type Functions struct {
	Total int      `json:"total"`
	Files []string `json:"files"` // such as "api/users/[id].ts"
}

// testFileRe matches the files functions-build.mjs leaves out besides those
// walkFunctions does.
var testFileRe = regexp.MustCompile(`\.(test|spec)\.[^.]+$|\.hanrel\.`)

func functionsLabel(api string) string {
	f, size := Functions{Files: []string{}}, 0
	walkFunctions(api, func(rel string) bool {
		if testFileRe.MatchString(rel) {
			return true
		}
		f.Total++
		if size += 6*len(rel) + 8; size < MaxFunctionsLabel-100 { // 6: the longest JSON escape of a byte; 100: what is around the list
			f.Files = append(f.Files, "api/"+rel)
		}
		return true
	})
	b, _ := json.Marshal(f) // strings and a number do not fail
	return FunctionsLabel + "=" + string(b)
}

// Route is the URL path of a function file: "/api/users/[id]" for
// "api/users/[id].ts".
func Route(file string) string {
	p := strings.TrimSuffix(file, filepath.Ext(file))
	if p = strings.TrimSuffix(p, "/index"); p == "" {
		return "/"
	}
	return "/" + p
}
