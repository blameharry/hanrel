package build

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/blameharry/hanrel/internal/validate"
)

const (
	maxManifest      = 1 << 20
	maxLockfile      = 32 << 20
	maxManifests     = 5000
	maxGlobs         = 1000    // patterns that name a workspace's packages
	maxGlob          = 200     // bytes of one
	maxWorkspaceWalk = 500_000 // entries looked at
)

// lockfiles and manifests are what a package manager reads to install.
var (
	lockfiles = []string{"package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "yarn.lock", "bun.lock", "bun.lockb"}
	manifests = []string{"package.json", "pnpm-workspace.yaml", ".npmrc", ".yarnrc", ".yarnrc.yml", ".pnpmfile.cjs"}
)

// workspaceOf returns the directory, relative to the repo, of the workspace
// the app in rootDir (checked by inRepo) installs from: the closest one above
// it that has the app as a member, unless the app has a lockfile of its own. ok
// is false when there is none: the app then installs on its own, which is an
// error if it would ask the registry for a package of a workspace it is in or
// next to.
func workspaceOf(repo, rootDir string) (rel string, ok bool, err error) {
	own := anyRegular(filepath.Join(repo, filepath.FromSlash(rootDir)), lockfiles)
	for rel = path.Dir(rootDir); ; rel = path.Dir(rel) {
		globs, err := workspaceGlobs(filepath.Join(repo, filepath.FromSlash(rel)))
		if err != nil {
			return "", false, err
		}
		if err := checkGlobs(globs); err != nil {
			return "", false, err
		}
		app := strings.TrimPrefix(rootDir, rel+"/") // rel is "." or a parent
		member := isMember(globs, app)
		if member && !own {
			return rel, true, nil
		}
		if len(globs) > 0 {
			if err := checkOwnPackages(repo, rel, rootDir, globs, member); err != nil {
				return "", false, err
			}
		}
		if member || rel == "." {
			return "", false, nil
		}
	}
}

// maxNamesakes bounds how many packages with the name of a dependency are
// matched against the workspace's patterns, which the repo can make slow.
const maxNamesakes = 20

// checkOwnPackages refuses an app that installs outside the workspace at rel,
// next to or in it, but depends on one of its packages by name: the package
// manager would ask the public registry for that name, where anyone can have
// registered it (dependency confusion). For an app that is no member a package
// counts only if it is private: an example may well use the published version.
func checkOwnPackages(repo, rel, rootDir string, globs []string, member bool) error {
	raw, ok, err := readCapped(filepath.Join(repo, filepath.FromSlash(rootDir)), "package.json", maxPackageJSON)
	if err != nil || !ok {
		return err
	}
	deps, err := registryDeps(raw)
	if err != nil || len(deps) == 0 {
		return err
	}
	namesakes := 0
	return walkManifests(filepath.Join(repo, filepath.FromSlash(rel)), func(p string, data []byte) error {
		if path.Base(p) != "package.json" || path.Dir(p) == "." {
			return nil
		}
		var pkg struct{ Name, Private any }
		if json.Unmarshal(data, &pkg) != nil {
			return nil // no package manager takes it for a package either
		}
		name, _ := pkg.Name.(string)
		if !deps[name] || !member && pkg.Private != true {
			return nil
		}
		if namesakes++; namesakes <= maxNamesakes && !isMember(globs, path.Dir(p)) {
			return nil
		}
		where, fix := "in "+rel, "add "+rootDir+" to the workspace"
		if rel == "." {
			where = "at the repo root"
		}
		if member {
			fix = "remove the lockfile in " + rootDir + ", so that it is installed from the workspace"
		}
		return fmt.Errorf("%w: %s depends on %q, a package of the workspace %s, but is installed without that workspace, so the public registry would be asked for that name: %s", validate.ErrInvalid, rootDir, name, where, fix)
	})
}

// registryDeps are the names that installing the package.json raw may ask the
// registry for: its dependencies and what they are an alias of, without those
// that come from a path, a git repo or a URL.
func registryDeps(raw []byte) (map[string]bool, error) {
	var pkg struct {
		Dependencies, DevDependencies, OptionalDependencies, PeerDependencies map[string]any
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return nil, fmt.Errorf("%w: package.json: not valid JSON or has an unexpected field type", validate.ErrInvalid)
	}
	names := map[string]bool{}
	for _, deps := range []map[string]any{pkg.Dependencies, pkg.DevDependencies, pkg.OptionalDependencies, pkg.PeerDependencies} {
		for name, v := range deps {
			spec, _ := v.(string)
			alias, npm := strings.CutPrefix(spec, "npm:")
			if !npm && !strings.HasPrefix(spec, "catalog:") && strings.ContainsAny(spec, ":/") {
				continue
			}
			names[name] = true
			if i := strings.LastIndexByte(alias, '@'); i > 0 {
				alias = alias[:i]
			}
			if npm {
				names[alias] = true
			}
		}
	}
	return names, nil
}

// workspaceGlobs are the member patterns of the workspace dir is the root of,
// none if it is not one.
func workspaceGlobs(dir string) ([]string, error) {
	raw, ok, err := readCapped(dir, "pnpm-workspace.yaml", maxManifest)
	if err != nil {
		return nil, err
	}
	if ok {
		var ws struct {
			Packages []string `yaml:"packages"`
		}
		if err := yaml.Unmarshal(raw, &ws); err != nil {
			return nil, fmt.Errorf("%w: pnpm-workspace.yaml: not valid YAML", validate.ErrInvalid)
		}
		return ws.Packages, nil
	}
	raw, ok, err = readCapped(dir, "package.json", maxPackageJSON)
	if err != nil || !ok {
		return nil, err
	}
	// "workspaces" is a list, or {"packages": list}.
	var pkg struct {
		Workspaces json.RawMessage `json:"workspaces"`
	}
	var list []string
	var obj struct {
		Packages []string `json:"packages"`
	}
	if json.Unmarshal(raw, &pkg) != nil || pkg.Workspaces == nil {
		return nil, nil
	}
	if json.Unmarshal(pkg.Workspaces, &list) == nil {
		return list, nil
	}
	_ = json.Unmarshal(pkg.Workspaces, &obj) // anything else names no members
	return obj.Packages, nil
}

// checkGlobs bounds what isMember works on: the patterns come from the repo.
func checkGlobs(globs []string) error {
	if len(globs) > maxGlobs {
		return fmt.Errorf("%w: workspace: more than %d package patterns", validate.ErrInvalid, maxGlobs)
	}
	for _, g := range globs {
		if len(g) > maxGlob || !utf8.ValidString(g) {
			return fmt.Errorf("%w: workspace: a package pattern must be valid UTF-8 of at most %d bytes", validate.ErrInvalid, maxGlob)
		}
	}
	return nil
}

// isMember reports whether the patterns (checked by checkGlobs) name dir; a
// later "!pattern" takes it out again. A pattern with syntax hanrel does not
// know counts as a match: the package manager then says what is wrong.
func isMember(globs []string, dir string) bool {
	in := false
	parts := strings.Split(dir, "/")
	for _, g := range globs {
		g, not := strings.CutPrefix(g, "!")
		g = strings.Trim(strings.TrimPrefix(g, "./"), "/")
		if strings.ContainsAny(g, "{}[]()") {
			in = in || !not
		} else if matchParts(strings.Split(g, "/"), parts) {
			in = !not
		}
	}
	return in
}

// matchParts matches a path against a pattern part by part, where "**" is any
// number of parts. It is no regular expression, which the repo could make
// expensive or invalid: the work is at most len(glob) times len(parts) matches.
func matchParts(glob, parts []string) bool {
	// ok[i] is whether the pattern so far matches the first i parts.
	ok := make([]bool, len(parts)+1)
	ok[0] = true
	for _, g := range glob {
		next := make([]bool, len(parts)+1)
		if g == "**" {
			next[0] = ok[0]
			for i := range parts {
				next[i+1] = ok[i+1] || next[i]
			}
		} else {
			for i, p := range parts {
				if ok[i] {
					m, err := path.Match(g, p) // a bad pattern matches nothing
					next[i+1] = m && err == nil
				}
			}
		}
		ok = next
	}
	return ok[len(parts)]
}

// inWorkspace makes d, an app in rootDir ("" is the root of the repo), build
// from its workspace if it is in one: it returns the new build context and d
// with Workspace, AppDir and the workspace's package manager. An app without a
// package manager installs nothing, and stays as it is.
func inWorkspace(repo, src, rootDir string, d Detected) (string, Detected, error) {
	if d.PM == "" {
		return src, d, nil
	}
	rel, ok := "", false
	var err error
	if rootDir != "" {
		if rel, ok, err = workspaceOf(repo, rootDir); err != nil {
			return "", Detected{}, err
		}
	}
	if !ok {
		globs, err := workspaceGlobs(src)
		d.Workspace = len(globs) > 0
		return src, d, err
	}
	if d.Kind == KindRailpack {
		// ponytail: Railpack plans one directory. Upgrade path: plan the workspace
		// with build and start commands for the one package.
		return "", Detected{}, fmt.Errorf("%w: %s is a package of a workspace, and Railpack would install it without that workspace, asking the public registry for the workspace's own packages. Build the workspace instead: set rootDir to the workspace's directory (none if that is the repo root), give its package.json a build script, and set the service's command, such as node %s/server.js. Or add a Dockerfile", validate.ErrInvalid, rootDir, rootDir)
	}
	if src, err = inRepo(repo, rel, true); err != nil {
		return "", Detected{}, err
	}
	// The docker CLI reads this one, and would follow a symlink to a host file.
	if fi, err := os.Lstat(filepath.Join(src, ".dockerignore")); err == nil && !fi.Mode().IsRegular() {
		return "", Detected{}, fmt.Errorf("%w: .dockerignore: must be a regular file, not a symlink", validate.ErrInvalid)
	}
	var pkg struct {
		PackageManager *string `json:"packageManager"`
	}
	raw, ok, err := readCapped(src, "package.json", maxPackageJSON)
	if err != nil {
		return "", Detected{}, err
	}
	if ok {
		if err := json.Unmarshal(raw, &pkg); err != nil {
			return "", Detected{}, fmt.Errorf("%w: package.json: not valid JSON or has an unexpected field type", validate.ErrInvalid)
		}
	}
	if d.PM, d.Lockfile, err = packageManager(src, pkg.PackageManager); err != nil {
		return "", Detected{}, err
	}
	if d.AppDir, err = filepath.Rel(filepath.FromSlash(rel), filepath.FromSlash(rootDir)); err != nil {
		return "", Detected{}, err
	}
	d.Workspace, d.AppDir = true, filepath.ToSlash(d.AppDir)
	return src, d, nil
}

// copyManifests copies every file of the workspace at src that decides what an
// install does to dst, so the install layer stays cached while source changes.
func copyManifests(src, dst string) error {
	return walkManifests(src, func(rel string, data []byte) error {
		out := filepath.Join(dst, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
			return err
		}
		return os.WriteFile(out, data, 0o600)
	})
}

// walkManifests calls visit with the "/" separated path and the content of
// every file of the workspace at src that decides what an install does. src is
// attacker controlled: symlinks are skipped, sizes and counts capped.
func walkManifests(src string, visit func(rel string, data []byte) error) error {
	found, seen := 0, 0
	return filepath.WalkDir(src, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if seen++; seen > maxWorkspaceWalk {
			return fmt.Errorf("%w: workspace: more than %d files", validate.ErrInvalid, maxWorkspaceWalk)
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if e.IsDir() {
			// Yarn's cache of a zero install can be huge; the install fetches
			// what it needs.
			if slices.Contains([]string{".git", "node_modules", ".next"}, e.Name()) || filepath.ToSlash(rel) == ".yarn/cache" {
				return fs.SkipDir
			}
			return nil
		}
		top, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
		limit := int64(maxManifest)
		switch {
		case slices.Contains(lockfiles, e.Name()):
			limit = maxLockfile
		case slices.Contains(manifests, e.Name()):
		case top == "patches", top == ".yarn": // patched packages, and yarn's own release and plugins
			limit = maxLockfile
		default:
			return nil
		}
		if fi, err := e.Info(); err == nil && fi.Size() > limit && limit == maxManifest && filepath.Dir(rel) != "." {
			return nil // a test fixture, not a package
		}
		data, ok, err := readCapped(filepath.Dir(p), e.Name(), limit)
		if err != nil || !ok {
			return err
		}
		if found++; found > maxManifests {
			return fmt.Errorf("%w: workspace: more than %d package files", validate.ErrInvalid, maxManifests)
		}
		return visit(filepath.ToSlash(rel), data)
	})
}
