package build

import (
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
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/blameharry/hanrel/internal/validate"
)

const (
	maxManifest      = 1 << 20
	maxLockfile      = 32 << 20
	maxManifests     = 5000
	maxGlobs         = 1000       // patterns that name a workspace's packages
	maxGlob          = 200        // bytes of one
	maxMatching      = 20_000_000 // path parts matched against parts of patterns, in one build
	maxWorkspaceWalk = 500_000    // entries looked at
)

// lockfiles and manifests are what a package manager reads to install.
var (
	lockfiles = []string{"package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "yarn.lock", "bun.lock", "bun.lockb"}
	manifests = []string{"package.json", "pnpm-workspace.yaml", ".npmrc", ".yarnrc", ".yarnrc.yml", ".pnpmfile.cjs"}
)

// repoPackage is a directory of the repo with a package.json.
type repoPackage struct {
	name, version string
	deps          map[string][]string // what its install may ask the registry for, and the versions it wants
	scripts       bool                // it has a script that runs when it is installed
	bad           string              // why hanrel cannot read it, "" if it can
}

// repoPackages finds the packages of the repo by their directory. The repo is
// attacker controlled: nothing outside it is read, sizes and counts are capped.
func repoPackages(repo string) (map[string]*repoPackage, error) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	pkgs, seen := map[string]*repoPackage{}, 0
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
			pkg, err := readPackage(filepath.Join(repo, filepath.FromSlash(dir)))
			if err != nil {
				return err
			}
			pkgs[dir] = pkg
		case name == "package.yaml", name == "package.json5": // pnpm reads these too
			if pkgs[dir] == nil {
				pkgs[dir] = &repoPackage{bad: "it has a " + name + ", and hanrel reads package.json only"}
			}
		case e.Type()&fs.ModeSymlink != 0:
			// A link to a file, or to nothing, is no package.
			if _, err := root.Stat(p + "/package.json"); err == nil || !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				pkgs[p] = &repoPackage{bad: "it is a symlink"}
			}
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
		Version                                                               any
		Dependencies, DevDependencies, OptionalDependencies, PeerDependencies map[string]any
		Scripts                                                               map[string]any
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return &repoPackage{bad: "its package.json is not valid JSON or has an unexpected field type"}, nil
	}
	pkg := &repoPackage{name: v.Name, deps: map[string][]string{}}
	pkg.version, _ = v.Version.(string)
	for _, deps := range []map[string]any{v.PeerDependencies, v.OptionalDependencies, v.DevDependencies, v.Dependencies} {
		for name, spec := range deps {
			spec, _ := spec.(string)
			alias, npm := strings.CutPrefix(spec, "npm:")
			if !npm && !strings.HasPrefix(spec, "catalog:") && !strings.HasPrefix(spec, "workspace:") && strings.ContainsAny(spec, ":/") {
				continue // a path, a git repo or a URL
			}
			pkg.deps[name] = append(pkg.deps[name], spec)
			if i := strings.LastIndexByte(alias, '@'); npm && i > 0 {
				pkg.deps[alias[:i]] = append(pkg.deps[alias[:i]], alias[i+1:])
			} else if npm {
				pkg.deps[alias] = append(pkg.deps[alias], "")
			}
		}
	}
	for _, s := range installScripts {
		pkg.scripts = pkg.scripts || v.Scripts[s] != nil
	}
	return pkg, nil
}

// workspace is a directory whose install covers packages below it.
type workspace struct {
	dir   string // relative to the repo, "." is its root
	globs []memberGlob
}

type memberGlob struct {
	not   bool
	parts []string
}

// readWorkspace returns the workspace in dir. It has no globs if it is none.
func readWorkspace(repo, dir string) (workspace, error) {
	w := workspace{dir: dir}
	for _, name := range []string{"package.json", "pnpm-workspace.yaml"} {
		if fi, err := os.Lstat(filepath.Join(repo, filepath.FromSlash(dir), name)); err == nil && !fi.Mode().IsRegular() {
			return w, fmt.Errorf("%w: %s in %s: must be a regular file, not a symlink", validate.ErrInvalid, name, where(dir))
		}
	}
	patterns, err := workspaceGlobs(filepath.Join(repo, filepath.FromSlash(dir)))
	if err != nil {
		return w, err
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

// workspaceGlobs are the member patterns of the workspace dir is the root of,
// none if it is not one. A pnpm-workspace.yaml may have settings only, also
// next to another package manager's workspace.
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
		if len(ws.Packages) > 0 {
			return ws.Packages, nil
		}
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
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return nil, fmt.Errorf("%w: package.json: not valid JSON", validate.ErrInvalid)
	}
	if pkg.Workspaces == nil || json.Unmarshal(pkg.Workspaces, &list) == nil {
		return list, nil
	}
	if json.Unmarshal(pkg.Workspaces, &obj) != nil {
		return nil, fmt.Errorf("%w: package.json: workspaces must be a list of directories", validate.ErrInvalid)
	}
	return obj.Packages, nil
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
// One rule keeps the names of the repo's own packages from the public registry,
// where anyone may have registered them (dependency confusion): an install that
// needs one of them must have a lockfile that covers it. hanrel installs that
// frozen, so what it gets is what the lockfile says.
func inWorkspace(repo, src, rootDir string, d Detected) (string, Detected, error) {
	if d.PM == "" {
		return src, d, nil
	}
	pkgs, err := repoPackages(repo)
	if err != nil {
		return "", Detected{}, err
	}
	app, left := path.Clean(rootDir), maxMatching // path.Clean("") is "."
	own, err := readWorkspace(repo, app)
	if err != nil {
		return "", Detected{}, err
	}
	around := []workspace{own} // the workspaces the app is in, next to or the root of
	home := -1                 // the one of them it is a package of
	for dir := app; dir != "."; {
		dir = path.Dir(dir)
		w, err := readWorkspace(repo, dir)
		if err != nil {
			return "", Detected{}, err
		}
		around = append(around, w)
		if home < 0 {
			in, err := w.has(app, &left)
			if err != nil {
				return "", Detected{}, err
			}
			if in {
				home = len(around) - 1
			}
		}
	}
	for dir, pkg := range pkgs {
		if pkg.bad == "" {
			continue
		}
		for _, w := range around {
			in, err := w.has(dir, &left)
			if err != nil {
				return "", Detected{}, err
			}
			if in || dir == w.dir {
				return "", Detected{}, fmt.Errorf("%w: %s: hanrel cannot tell which package of the workspace this is: %s", validate.ErrInvalid, dir, pkg.bad)
			}
		}
	}

	if home >= 0 && d.Kind != KindRailpack && !d.Lockfile {
		w := around[home]
		wsrc, wd, err := fromWorkspace(repo, w.dir, app, d)
		if err != nil {
			return "", Detected{}, err
		}
		need, err := uncovered(repo, w, pkgs, &wd, &left)
		if err != nil {
			return "", Detected{}, err
		}
		if need == nil {
			return wsrc, wd, nil
		}
		// Without a lockfile the workspace cannot be installed. An app that needs
		// none of the repo's packages can do without it.
		if wd.Lockfile || dependsOnAny(pkgs, app) {
			return "", Detected{}, need.refuse("")
		}
		d.LeftWorkspace = true
	}
	need, err := uncovered(repo, own, pkgs, &d, &left)
	if err != nil {
		return "", Detected{}, err
	}
	if need != nil {
		hint := ""
		if home >= 0 && d.Kind == KindRailpack {
			hint = fmt.Sprintf(". Railpack installs %s without its workspace: with the lockfile committed, set rootDir to the workspace's directory (none if that is the repo root), give its package.json a build script, and set the service's command, such as node %s/server.js; or use a Dockerfile", app, app)
		}
		return "", Detected{}, need.refuse(hint)
	}
	return src, d, nil
}

// dependsOnAny reports whether the package in dir depends on another of pkgs.
func dependsOnAny(pkgs map[string]*repoPackage, dir string) bool {
	for at, pkg := range pkgs {
		if _, ok := pkgs[dir].deps[pkg.name]; ok && at != dir {
			return true
		}
	}
	return false
}

// fromWorkspace is d, the app in the directory app, for a build from the
// workspace in dir: its context, and its AppDir and package manager.
func fromWorkspace(repo, dir, app string, d Detected) (string, Detected, error) {
	src := repo
	var err error
	if dir != "." {
		if src, err = inRepo(repo, dir, true); err != nil {
			return "", Detected{}, err
		}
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
	d.AppDir = strings.TrimPrefix(app, dir+"/") // dir is "." or a parent
	return src, d, nil
}

// missing is why an install may ask the registry for a package of the repo.
type missing struct{ dir, dep, at, why, fix string }

func (m missing) refuse(hint string) error {
	return fmt.Errorf("%w: %s depends on %q, which is a package of this repo (%s), but %s. The public registry could then be asked for that name, where anyone may have registered it. %s%s", validate.ErrInvalid, where(m.dir), m.dep, m.at, m.why, m.fix, hint)
}

func where(dir string) string {
	if dir == "." {
		return "the repo root"
	}
	return dir
}

// uncovered returns the first dependency on a package of the repo that the
// install of w (every package of it, or its directory alone) could get from the
// registry, nil if there is none. It sets what d has to know about that install.
func uncovered(repo string, w workspace, pkgs map[string]*repoPackage, d *Detected, left *int) (*missing, error) {
	d.Workspace, d.Source, d.OwnPackages = len(w.globs) > 0, false, false
	named, members, installed := map[string][]string{}, map[string]bool{}, []string{}
	for _, dir := range slices.Sorted(maps.Keys(pkgs)) {
		named[pkgs[dir].name] = append(named[pkgs[dir].name], dir)
		in, err := w.has(dir, left)
		if err != nil {
			return nil, err
		}
		if in {
			members[dir] = true
			d.Source = d.Source || pkgs[dir].scripts
		}
		if in || dir == w.dir {
			installed = append(installed, dir)
		}
	}
	lock := ""
	if d.Lockfile {
		for _, name := range pmLockfiles[d.PM] {
			b, _, err := readCapped(filepath.Join(repo, filepath.FromSlash(w.dir)), name, maxLockfile)
			if err != nil {
				return nil, err
			}
			lock += string(b) + "\n"
		}
	}
	listed := lockedNames(lock)
	for _, dir := range installed {
		for _, dep := range slices.Sorted(maps.Keys(pkgs[dir].deps)) {
			at := slices.DeleteFunc(slices.Clone(named[dep]), func(at string) bool { return at == dir })
			if len(at) == 0 {
				continue
			}
			d.OwnPackages = true
			m := &missing{dir: dir, dep: dep, at: where(at[0])}
			switch {
			case !d.Lockfile:
				m.why, m.fix = fmt.Sprintf("%s has no lockfile of %s", where(w.dir), d.PM), "Commit your lockfile"
				return m, nil
			case d.PM == PMYarn && d.Workspace:
				at = slices.DeleteFunc(at, func(at string) bool { return !members[at] })
				if yarn1Links(lock, dep, pkgs[dir].deps[dep], at, pkgs) {
					continue
				}
				m.why = "yarn 1 does not keep a workspace's own packages in yarn.lock, and it is not certain that it would take the repo's copy"
				m.fix = `Give that package a plain version such as 1.2.3, depend on it as "*" or ^1.2.3, and take entries for it out of yarn.lock; or use another package manager`
				return m, nil
			case !listed[dep]:
				m.why, m.fix = "the lockfile does not list it", "Update your lockfile and commit it"
				return m, nil
			}
		}
	}
	return nil, nil
}

// lockedNames are the package names a lockfile of any package manager has
// somewhere. That is enough: a frozen install fails if the rest does not fit.
func lockedNames(lock string) map[string]bool {
	names := map[string]bool{}
	for _, t := range strings.FieldsFunc(lock, func(r rune) bool {
		return r > unicode.MaxASCII || !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("-_.~@/", r)
	}) {
		if i := strings.LastIndex(t, "node_modules/"); i >= 0 {
			t = t[i+len("node_modules/"):]
		}
		if i := strings.LastIndexByte(t, '@'); i > 0 {
			t = t[:i]
		}
		names[t] = true
	}
	return names
}

var plainVersionRe = regexp.MustCompile(`^([~^]?)([0-9]{1,9})\.([0-9]{1,9})\.([0-9]{1,9})$`)

// yarn1Links reports whether yarn 1 is certain to take dep from the repo, or
// from what yarn.lock pins. It installs what the lockfile lacks even when that
// is frozen, and links a package of the workspace only if its version fits.
// at are the workspace's packages of that name.
func yarn1Links(lock, dep string, specs, at []string, pkgs map[string]*repoPackage) bool {
	if len(at) == 0 { // a package elsewhere in the repo: pinned, or not
		return !slices.ContainsFunc(specs, func(s string) bool { return !yarn1Pins(lock, dep+"@"+s) })
	}
	v := plainVersionRe.FindStringSubmatch(pkgs[at[0]].version)
	if len(at) > 1 || v == nil || v[1] != "" || lockedNames(lock)[dep] {
		return false
	}
	return !slices.ContainsFunc(specs, func(s string) bool { return !fits(s, v) })
}

// yarn1Pins reports whether yarn.lock has an entry for pattern: a line without
// indentation that lists patterns, quoted where they need it.
func yarn1Pins(lock, pattern string) bool {
	for l := range strings.Lines(lock) {
		list, ok := strings.CutSuffix(strings.TrimRight(l, "\r\n"), ":")
		if !ok || strings.HasPrefix(l, " ") {
			continue
		}
		for p := range strings.SplitSeq(list, ", ") {
			if strings.Trim(p, `"`) == pattern {
				return true
			}
		}
	}
	return false
}

// fits reports whether the range spec certainly holds the version v (a match of
// plainVersionRe). Only the plain forms are certain.
func fits(spec string, v []string) bool {
	if spec == "*" {
		return true
	}
	s := plainVersionRe.FindStringSubmatch(spec)
	if s == nil {
		return false
	}
	var want, have [3]int
	for i := range want {
		want[i], _ = strconv.Atoi(s[i+2]) // at most nine digits
		have[i], _ = strconv.Atoi(v[i+2])
	}
	switch s[1] {
	case "":
		return want == have
	case "~":
		return want[0] == have[0] && want[1] == have[1] && have[2] >= want[2]
	default: // ^, which means something else below 1.0.0
		return want[0] > 0 && want[0] == have[0] && slices.Compare(have[1:], want[1:]) >= 0
	}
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
