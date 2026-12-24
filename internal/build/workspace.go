package build

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/blameharry/hanrel/internal/validate"
)

const (
	maxManifest      = 1 << 20
	maxLockfile      = 32 << 20
	maxManifests     = 5000
	maxPackages      = 20_000     // packages that matter to an app
	maxPackageBytes  = 32 << 20   // their package.json files together: they are kept while the app is planned, at several times this
	maxGlobs         = 1000       // patterns that name a workspace's packages
	maxGlob          = 200        // bytes of one
	maxMatching      = 20_000_000 // path parts matched against parts of patterns, in one build
	maxWorkspaceWalk = 500_000    // entries looked at
)

// lockfiles and manifests are what a package manager reads to install.
var (
	lockfiles = []string{"package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "yarn.lock", "bun.lock", "bun.lockb"}
	manifests = []string{"package.json", "pnpm-workspace.yaml", ".npmrc", ".yarnrc", ".yarnrc.yml", "bunfig.toml", ".pnpmfile.cjs"}
)

// repoPackage is a directory of the repo with a package.json.
type repoPackage struct {
	name        string
	deps, peers map[string]bool // what its install may ask the registry for
	local       bool            // it depends on a directory
	known       bool            // it is a package of a workspace that matters to the app
	scripts     bool            // it has a script that runs when it is installed
	bad         string          // why hanrel cannot read it, "" if it can
}

// repoPackages finds the packages of the repo that matters picks, by their
// directory; the others are not even read, for a repo can have any number of
// fixtures. The repo is attacker controlled: nothing outside it is read, sizes
// and counts are capped.
func repoPackages(repo string, matters func(dir string) (bool, error)) (map[string]*repoPackage, error) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	pkgs, seen, size := map[string]*repoPackage{}, 0, int64(0)
	err = fs.WalkDir(root.FS(), ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if seen++; seen > maxWorkspaceWalk {
			return fmt.Errorf("%w: repo: more than %d files", validate.ErrInvalid, maxWorkspaceWalk)
		}
		dir, name := path.Split(p)
		dir = path.Clean(dir)
		switch {
		case e.IsDir():
			if slices.Contains([]string{".git", "node_modules", ".next"}, name) {
				return fs.SkipDir
			}
		case name == "package.json":
			if ok, err := matters(dir); !ok || err != nil {
				return err
			}
			fi, err := e.Info()
			if err != nil {
				return err
			}
			if fi.Size() <= maxPackageJSON { // a larger one is not read
				size += fi.Size()
			}
			if size > maxPackageBytes {
				return fmt.Errorf("%w: workspace: its package.json files are larger than %d MB together", validate.ErrInvalid, maxPackageBytes>>20)
			}
			pkg, err := readPackage(filepath.Join(repo, filepath.FromSlash(dir)))
			if err != nil {
				return err
			}
			pkgs[dir] = pkg
		case name == "package.yaml", name == "package.json5": // pnpm reads these too
			ok, err := matters(dir)
			if err != nil {
				return err
			}
			if ok && pkgs[dir] == nil {
				pkgs[dir] = &repoPackage{bad: "it has a " + name + ", and hanrel reads package.json only"}
			}
		case e.Type()&fs.ModeSymlink != 0:
			// A link to a file, or to nothing, is no package. That comes first: a
			// repo can have any number of links, and matters remembers its packages.
			if _, err := root.Stat(p + "/package.json"); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				return nil
			}
			if ok, err := matters(p); !ok || err != nil {
				return err
			}
			pkgs[p] = &repoPackage{bad: "it is a symlink"}
		}
		if len(pkgs) > maxPackages {
			return fmt.Errorf("%w: workspace: more than %d packages", validate.ErrInvalid, maxPackages)
		}
		return nil
	})
	return pkgs, err
}

// installScripts are the scripts package managers run for a workspace's
// packages during the install.
var installScripts = []string{"preinstall", "install", "postinstall", "prepublish", "preprepare", "prepare", "postprepare"}

// readPackage reads the package.json in dir. What is wrong with it goes to bad:
// that matters only if the package turns out to be of use.
func readPackage(dir string) (*repoPackage, error) {
	raw, ok, err := readCapped(dir, "package.json", maxPackageJSON)
	if errors.Is(err, validate.ErrInvalid) {
		return &repoPackage{bad: fmt.Sprintf("its package.json is larger than %d bytes", maxPackageJSON)}, nil
	}
	if err != nil {
		return nil, err
	}
	if !ok {
		return &repoPackage{bad: "its package.json is not a regular file"}, nil
	}
	var v struct {
		Name                                                                  string
		Dependencies, DevDependencies, OptionalDependencies, PeerDependencies map[string]any
		Scripts                                                               map[string]any
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return &repoPackage{bad: "its package.json is not valid JSON or has an unexpected field type"}, nil
	}
	pkg := &repoPackage{name: v.Name, deps: map[string]bool{}, peers: map[string]bool{}}
	for _, deps := range []map[string]any{v.Dependencies, v.DevDependencies, v.OptionalDependencies} {
		for name, spec := range deps {
			spec, _ := spec.(string)
			protocol, _, ok := strings.Cut(spec, ":")
			if !ok && strings.Contains(spec, "/") || ok && !slices.Contains([]string{"npm", "workspace", "catalog"}, protocol) {
				pkg.local = true // or a git repo or a URL, which does no harm
				continue
			}
			pkg.deps[name] = true
		}
	}
	for name := range v.PeerDependencies {
		pkg.peers[name] = true
	}
	for _, s := range installScripts {
		pkg.scripts = pkg.scripts || v.Scripts[s] != nil
	}
	return pkg, nil
}

// workspace is a directory whose install covers packages below it.
type workspace struct {
	dir   string // relative to the repo, "." is its root
	pm    PM     // what installs it
	lock  bool   // that has its lockfile there
	globs []memberGlob
}

type memberGlob struct {
	not   bool
	parts []string
}

// readWorkspace returns the workspace in dir, as the package manager that hanrel
// runs there sees it: pnpm has its own list of packages, and the others read
// package.json. It has no globs if it is none.
func readWorkspace(repo, dir string) (workspace, error) {
	w, abs := workspace{dir: dir}, filepath.Join(repo, filepath.FromSlash(dir))
	raw, ok, err := readDecider(abs, "package.json")
	if err != nil {
		return w, err
	}
	// "workspaces" is a list, or {"packages": list}.
	var pkg struct {
		PackageManager *string         `json:"packageManager"`
		Workspaces     json.RawMessage `json:"workspaces"`
	}
	if ok && json.Unmarshal(raw, &pkg) != nil {
		return w, fmt.Errorf("%w: package.json: not valid JSON or has an unexpected field type", validate.ErrInvalid)
	}
	if w.pm, w.lock, err = packageManager(abs, pkg.PackageManager); err != nil {
		return w, err
	}
	if !w.lock && pkg.PackageManager == nil && pkg.Workspaces == nil {
		if _, err := os.Lstat(filepath.Join(abs, "pnpm-workspace.yaml")); err == nil {
			w.pm = PMPnpm // nothing else says so
		}
	}
	var patterns []string
	var obj struct {
		Packages []string `json:"packages" yaml:"packages"`
	}
	switch {
	case w.pm == PMPnpm:
		if raw, _, err = readDecider(abs, "pnpm-workspace.yaml"); err != nil {
			return w, err
		}
		if yaml.Unmarshal(raw, &obj) != nil {
			return w, fmt.Errorf("%w: pnpm-workspace.yaml: not valid YAML", validate.ErrInvalid)
		}
		patterns = obj.Packages
	case pkg.Workspaces != nil && json.Unmarshal(pkg.Workspaces, &patterns) != nil:
		if json.Unmarshal(pkg.Workspaces, &obj) != nil {
			return w, fmt.Errorf("%w: package.json: workspaces must be a list of directories", validate.ErrInvalid)
		}
		patterns = obj.Packages
	}
	if len(patterns) > maxGlobs {
		return w, fmt.Errorf("%w: workspace: more than %d package patterns", validate.ErrInvalid, maxGlobs)
	}
	for _, p := range patterns {
		if len(p) > maxGlob || !utf8.ValidString(p) {
			return w, fmt.Errorf("%w: workspace: a package pattern must be valid UTF-8 of at most %d bytes", validate.ErrInvalid, maxGlob)
		}
		g, not := strings.CutPrefix(p, "!")
		all, ok := expandBraces(g)
		if !ok || strings.Contains(g, "(") || strings.Contains(g, "[!") {
			return w, fmt.Errorf("%w: workspace: hanrel does not know the syntax of the package pattern %q: use *, ** and {a,b} only", validate.ErrInvalid, p)
		}
		for _, g := range all {
			w.globs = append(w.globs, memberGlob{not, strings.Split(strings.Trim(strings.TrimPrefix(g, "./"), "/"), "/")})
		}
		if len(w.globs) > maxGlobs {
			return w, fmt.Errorf("%w: workspace: more than %d package patterns", validate.ErrInvalid, maxGlobs)
		}
	}
	return w, nil
}

// expandBraces returns the patterns that g, such as "{apps,libs}/*", stands for.
func expandBraces(g string) ([]string, bool) {
	out := []string{""}
	for {
		before, rest, open := strings.Cut(g, "{")
		if strings.Contains(before, "}") {
			return nil, false
		}
		for i := range out {
			out[i] += before
		}
		if !open {
			return out, true
		}
		in, after, closed := strings.Cut(rest, "}")
		if !closed || strings.Contains(in, "{") || !strings.Contains(in, ",") {
			return nil, false
		}
		var next []string
		for _, o := range out {
			for _, alt := range strings.Split(in, ",") {
				next = append(next, o+alt)
			}
		}
		if len(next) > maxGlobs {
			return nil, false
		}
		out, g = next, after
	}
}

// has reports whether dir, relative to the repo, is a package of w: a later
// "!pattern" takes it out again. left is what remains of maxMatching.
func (w workspace) has(dir string, left *int) (bool, error) {
	rel, below := strings.CutPrefix(dir, w.dir+"/")
	if w.dir == "." {
		rel, below = dir, dir != "."
	}
	if !below {
		return false, nil
	}
	in, parts := false, strings.Split(rel, "/")
	for _, g := range w.globs {
		if *left -= len(g.parts) * len(parts); *left < 0 {
			return false, fmt.Errorf("%w: workspace: too many package patterns for this many packages", validate.ErrInvalid)
		}
		if matchParts(g.parts, parts) {
			in = !g.not
		}
	}
	return in, nil
}

// readDecider reads a file that decides who is in a workspace: it may be
// missing, but not a link, which readCapped takes for missing.
func readDecider(dir, name string) ([]byte, bool, error) {
	if fi, err := os.Lstat(filepath.Join(dir, name)); err == nil && !fi.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: %s: must be a regular file, not a symlink", validate.ErrInvalid, name)
	}
	return readCapped(dir, name, maxManifest)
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

// inWorkspace decides where d, an app in rootDir ("" is the root of the repo),
// is installed and built: in the closest workspace it is a package of, unless
// it has a lockfile of its own, or on its own. It returns the build context and
// d for that. An app without a package manager installs nothing.
//
// The public registry may have somebody else's package under the name of one of
// the repo's own (dependency confusion). An install is never riskier here than
// the same package manager run at the root of the user's own checkout: what
// needs a package of the workspace needs a lockfile, and is installed frozen.
func inWorkspace(repo, src, rootDir string, d Detected) (string, Detected, error) {
	if d.PM == "" {
		return src, d, nil
	}
	app, left := path.Clean(rootDir), maxMatching // path.Clean("") is "."
	own, err := readWorkspace(repo, app)
	if err != nil {
		return "", Detected{}, err
	}
	if len(own.globs) > 0 {
		d.PM = own.pm
	}
	in := []workspace{own} // and the one it is a package of, if any
	for dir := app; dir != "." && len(in) == 1; {
		dir = path.Dir(dir)
		w, err := readWorkspace(repo, dir)
		if err != nil {
			return "", Detected{}, err
		}
		member, err := w.has(app, &left)
		if err != nil {
			return "", Detected{}, err
		}
		if member {
			in = append(in, w)
		}
	}
	known := map[string]bool{} // the packages of these workspaces
	pkgs, err := repoPackages(repo, func(dir string) (bool, error) {
		for _, w := range in {
			member, err := w.has(dir, &left)
			if err != nil {
				return false, err
			}
			if member {
				known[dir] = true
			}
		}
		// Taken out of its workspace, an app may depend on directories of its own.
		return known[dir] || dir == app || len(in) == 2 && (dir == in[1].dir || strings.HasPrefix(dir, app+"/")), nil
	})
	if err != nil {
		return "", Detected{}, err
	}
	if pkgs[app] == nil { // repoPackages does not look there
		return "", Detected{}, fmt.Errorf("%w: %s: an app cannot be in a node_modules, .next or .git directory", validate.ErrInvalid, app)
	}
	for dir, pkg := range pkgs {
		pkg.known = known[dir]
		if pkg.bad != "" && (pkg.known || dir == app || dir == in[len(in)-1].dir) {
			return "", Detected{}, fmt.Errorf("%w: %s: hanrel cannot tell which package of the workspace this is: %s", validate.ErrInvalid, dir, pkg.bad)
		}
	}

	var together *missing
	if len(in) == 2 && d.Kind != KindRailpack && !d.Lockfile {
		w, wsrc, wd := in[1], repo, d
		if w.dir != "." {
			if wsrc, err = inRepo(repo, w.dir, true); err != nil {
				return "", Detected{}, err
			}
		}
		// The docker CLI reads this one, and would follow a symlink to a host file.
		if fi, err := os.Lstat(filepath.Join(wsrc, ".dockerignore")); err == nil && !fi.Mode().IsRegular() {
			return "", Detected{}, fmt.Errorf("%w: .dockerignore: must be a regular file, not a symlink", validate.ErrInvalid)
		}
		wd.PM, wd.Lockfile = w.pm, w.lock
		wd.AppDir = strings.TrimPrefix(app, w.dir+"/") // w.dir is "." or a parent
		if together, err = unlocked(w, pkgs, &wd, false, &left); err != nil {
			return "", Detected{}, err
		}
		if together == nil {
			return wsrc, wd, nil
		}
		// Without a lockfile the workspace cannot be installed. An app that needs
		// none of its packages can do without it.
		d.LeftWorkspace = true
	}
	alone, err := unlocked(own, pkgs, &d, len(in) == 2, &left)
	switch {
	case err != nil:
		return "", Detected{}, err
	case alone != nil && together != nil:
		return "", Detected{}, together.refuse("")
	case alone != nil && len(in) == 2 && d.Kind == KindRailpack:
		return "", Detected{}, alone.refuse(fmt.Sprintf(". Railpack installs %s without its workspace: with the lockfile committed, set rootDir to the workspace's directory (none if that is the repo root), give its package.json a build script, and set the service's command, such as node %s/server.js; or use a Dockerfile", app, app))
	case alone != nil:
		return "", Detected{}, alone.refuse("")
	case len(in) == 2:
		return src, d, sameRegistries(repo, in[1].dir, app)
	}
	return src, d, nil
}

// registryRe finds, for each file that package managers read settings from, one
// that names a registry. A comment that does counts too.
var registryRe = map[string]*regexp.Regexp{
	".npmrc":              regexp.MustCompile(`(?i)registry`),
	".yarnrc":             regexp.MustCompile(`(?i)registry`),
	".yarnrc.yml":         regexp.MustCompile(`(?i)registry`),
	"bunfig.toml":         regexp.MustCompile(`(?i)registry|scopes`),
	"pnpm-workspace.yaml": regexp.MustCompile(`(?i)registr(y|ies)["']?\s*:`),
}

// sameRegistries refuses an app that is installed without its workspace in dir,
// if the workspace has registries of its own: without them a private package
// would be asked for at the public registry. The settings are not carried along,
// since they can name other files, plugins and tokens.
func sameRegistries(repo, dir, app string) error {
	for _, name := range slices.Sorted(maps.Keys(registryRe)) {
		root, _, err := readDecider(filepath.Join(repo, filepath.FromSlash(dir)), name)
		if err != nil {
			return err
		}
		own, _, err := readDecider(filepath.Join(repo, filepath.FromSlash(app)), name)
		if err != nil {
			return err
		}
		// A token for the public registry changes nothing.
		if registryRe[name].Match(bytes.ReplaceAll(root, []byte("//registry.npmjs.org/:"), nil)) && !bytes.Equal(root, own) {
			return fmt.Errorf("%w: %s is installed without its workspace, whose %s names a registry that would then not be used: put the same %s in %s, or build the workspace's directory", validate.ErrInvalid, app, name, name, app)
		}
	}
	return nil
}

// missing is a dependency on a package of the repo that no lockfile settles.
type missing struct {
	dir, dep, at, lockDir string
	pm                    PM
}

func (m missing) refuse(hint string) error {
	return fmt.Errorf("%w: %s depends on %q, which is a package of this repo (%s), but %s has no lockfile of %s. The public registry could then be asked for that name, where anyone may have registered it. Commit your lockfile%s", validate.ErrInvalid, where(m.dir), m.dep, where(m.at), where(m.lockDir), m.pm, hint)
}

func where(dir string) string {
	if dir == "." {
		return "the repo root"
	}
	return dir
}

// unlocked returns the first dependency on a known package in the install of w
// (every package of it, or its directory alone) if that has no lockfile, nil if
// there is none. It sets what d has to know about that install. takenOut is
// whether w.dir is a package of a workspace that is installed without it.
func unlocked(w workspace, pkgs map[string]*repoPackage, d *Detected, takenOut bool, left *int) (*missing, error) {
	d.Workspace, d.Source, d.OwnPackages = len(w.globs) > 0, false, false
	below := func(dir string) bool { return dir == w.dir || strings.HasPrefix(dir, w.dir+"/") }
	local := false // it takes something from a directory of its own
	for dir, pkg := range pkgs {
		local = local || takenOut && pkg.local && below(dir)
	}
	named, installed := map[string][]string{}, []string{}
	for _, dir := range slices.Sorted(maps.Keys(pkgs)) {
		if pkgs[dir].known {
			named[pkgs[dir].name] = append(named[pkgs[dir].name], dir)
		}
		in, err := w.has(dir, left)
		if err != nil {
			return nil, err
		}
		// What it takes from directories of its own brings dependencies too.
		if in || dir == w.dir || local && below(dir) {
			installed = append(installed, dir)
		}
		d.Source = d.Source || in && pkgs[dir].scripts
	}
	for _, dir := range installed {
		deps := maps.Clone(pkgs[dir].deps)
		if takenOut { // in a workspace, the packages it is a peer of are there
			maps.Copy(deps, pkgs[dir].peers)
		}
		for _, dep := range slices.Sorted(maps.Keys(deps)) {
			for _, at := range named[dep] {
				if at == dir {
					continue
				}
				d.OwnPackages = true
				if !d.Lockfile {
					return &missing{dir, dep, at, w.dir, d.PM}, nil
				}
			}
		}
	}
	return nil, nil
}

// copyManifests copies every file of the workspace at src that decides what an
// install does to dst, so the install layer stays cached while source changes.
// src is attacker controlled: symlinks are skipped, sizes and counts capped.
func copyManifests(src, dst string) error {
	copied, seen := 0, 0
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
		if copied++; copied > maxManifests {
			return fmt.Errorf("%w: workspace: more than %d package files", validate.ErrInvalid, maxManifests)
		}
		out := filepath.Join(dst, rel)
		if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
			return err
		}
		return os.WriteFile(out, data, 0o600)
	})
}
