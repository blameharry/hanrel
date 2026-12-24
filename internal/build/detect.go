package build

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/blameharry/hanrel/internal/validate"
)

// Kind is how a repo gets built.
type Kind string

// Build kinds, in detection order.
const (
	KindDockerfile Kind = "dockerfile"
	KindNext       Kind = "next"
	KindStatic     Kind = "static"
	KindFunctions  Kind = "functions"
	KindRailpack   Kind = "railpack"
)

// PM is a node package manager.
type PM string

// Package managers.
const (
	PMNpm       PM = "npm"
	PMPnpm      PM = "pnpm"
	PMYarn      PM = "yarn"
	PMYarnBerry PM = "yarn-berry"
	PMBun       PM = "bun"
)

// Detected is what Detect found in a checkout.
type Detected struct {
	Kind           Kind
	PM             PM     // set whenever package.json is used
	Lockfile       bool   // the chosen PM's lockfile exists; false means npm install, not npm ci
	Build          bool   // static and functions: run the build script
	HasBuildScript bool   // next, static and functions: scripts.build exists
	Workspace      bool   // what is built is the root of a workspace: the install needs the manifests of all its packages
	Source         bool   // a package of the workspace has a script the install runs: it needs the source, not just the manifests
	OwnPackages    bool   // the install needs packages of the repo itself, which its lockfile covers: it must be frozen
	LeftWorkspace  bool   // built without the workspace it is a package of, which has no lockfile
	AppDir         string // the app's directory below that workspace, "" for its root or an app of its own
	Branches       bool   // next only: the build cache is shared by a project's branch previews
	Publish        string // static only: the directory to serve; "" is found
}

// ErrNoBuildPlan means no supported way to build the repo was found.
var ErrNoBuildPlan = errors.New("could not detect how to build this repo: add a Dockerfile, or see the supported frameworks in the README")

const (
	maxPackageJSON = 1 << 20
	maxNextConfig  = 256 << 10
)

var (
	nextExportRe     = regexp.MustCompile("output\\s*:\\s*[\"'`]export[\"'`]")
	packageManagerRe = regexp.MustCompile(`^([a-z]+)@([0-9]{1,9})\.[0-9]{1,9}\.[0-9]{1,9}(\+[A-Za-z0-9.]{1,200})?$`)
	railpackDeps     = []string{"astro", "@remix-run/dev", "@react-router/dev", "@sveltejs/kit", "nuxt", "@tanstack/react-start", "@angular/ssr", "@solidjs/start", "@builder.io/qwik-city"}
	nonStaticMarkers = []string{"go.mod", "requirements.txt", "pyproject.toml", "Pipfile", "Gemfile", "composer.json", "Cargo.toml", "pom.xml", "build.gradle", "build.gradle.kts", "mix.exs", "deno.json"}
)

// Detect decides how to build the checkout at dir. dir is attacker-controlled:
// every file is Lstat'ed, symlinks and non-regular files count as absent
// (except a symlinked Dockerfile, .dockerignore or Dockerfile.dockerignore,
// which is an error: the docker CLI would follow it to a host file), and
// every file read is size-capped.
func Detect(dir string) (Detected, error) {
	for _, name := range []string{"Dockerfile", ".dockerignore", "Dockerfile.dockerignore"} {
		if fi, err := os.Lstat(filepath.Join(dir, name)); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
			return Detected{}, fmt.Errorf("%w: %s: must be a regular file, not a symlink", validate.ErrInvalid, name)
		}
	}
	if isRegular(dir, "Dockerfile") {
		return Detected{Kind: KindDockerfile}, nil
	}

	raw, ok, err := readCapped(dir, "package.json", maxPackageJSON)
	if err != nil {
		return Detected{}, err
	}
	if !ok {
		if !isRegular(dir, "index.html") {
			return Detected{Kind: KindRailpack}, nil
		}
		for _, m := range nonStaticMarkers {
			if isRegular(dir, m) {
				return Detected{Kind: KindRailpack}, nil
			}
		}
		return Detected{Kind: KindStatic}, nil
	}

	var pkg struct {
		Dependencies    map[string]json.RawMessage `json:"dependencies"`
		DevDependencies map[string]json.RawMessage `json:"devDependencies"`
		Scripts         map[string]json.RawMessage `json:"scripts"`
		PackageManager  *string                    `json:"packageManager"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return Detected{}, fmt.Errorf("%w: package.json: not valid JSON or has an unexpected field type", validate.ErrInvalid)
	}
	d := Detected{Kind: KindRailpack}
	if d.PM, d.Lockfile, err = packageManager(dir, pkg.PackageManager); err != nil {
		return Detected{}, err
	}
	has := func(name string) bool {
		_, a := pkg.Dependencies[name]
		_, b := pkg.DevDependencies[name]
		return a || b
	}
	_, buildScript := pkg.Scripts["build"]

	switch {
	case has("next"):
		// ponytail: regex on config text, not a JS parse. The Next wrapper
		// (Task 4) also refuses output: "export" at build time, so a miss
		// fails loudly instead of shipping the wrong thing.
		for _, ext := range []string{"js", "mjs", "cjs", "ts", "mts"} {
			cfg, ok, err := readCapped(dir, "next.config."+ext, maxNextConfig)
			if err != nil {
				return Detected{}, err
			}
			if ok && nextExportRe.Match(cfg) {
				d.Kind, d.Build, d.HasBuildScript = KindStatic, true, buildScript
				return d, nil
			}
		}
		d.Kind, d.HasBuildScript = KindNext, buildScript
	case anyOf(has, railpackDeps):
		// KindRailpack already.
	case (has("vite") || has("react-scripts")) && buildScript:
		d.Kind, d.Build, d.HasBuildScript = KindStatic, true, true
	}
	return d, nil
}

// detect is Detect, unless dockerfile names one: then that file must exist and
// is what builds dir.
func detect(dir, dockerfile string) (Detected, error) {
	if dockerfile == "" {
		d, err := Detect(dir)
		if err != nil {
			return d, err
		}
		return withFunctions(dir, d)
	}
	if _, err := inRepo(dir, dockerfile, false); err != nil {
		return Detected{}, err
	}
	// The docker CLI reads these too, and would follow a symlink to a host file.
	for _, name := range []string{".dockerignore", dockerfile + ".dockerignore"} {
		if fi, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(name))); err == nil && !fi.Mode().IsRegular() {
			return Detected{}, fmt.Errorf("%w: %s: must be a regular file, not a symlink", validate.ErrInvalid, name)
		}
	}
	return Detected{Kind: KindDockerfile}, nil
}

// detectStatic plans a static site: the package.json build script if there is
// one, else the files of publish (checked by validate.RepoPath), else the root,
// but only if Detect takes the repo for a plain static site.
func detectStatic(dir, publish string) (Detected, error) {
	d, err := Detect(dir) // refuses symlinked docker files, parses package.json
	if err != nil {
		return Detected{}, err
	}
	raw, ok, err := readCapped(dir, "package.json", maxPackageJSON)
	if err != nil {
		return Detected{}, err
	}
	var pkg struct {
		Scripts        map[string]json.RawMessage `json:"scripts"`
		PackageManager *string                    `json:"packageManager"`
	}
	if ok {
		if err := json.Unmarshal(raw, &pkg); err != nil { // Detect skips it when there is a Dockerfile
			return Detected{}, fmt.Errorf("%w: package.json: not valid JSON or has an unexpected field type", validate.ErrInvalid)
		}
	}
	_, script := pkg.Scripts["build"]
	switch {
	case script:
		out := Detected{Kind: KindStatic, Build: true, HasBuildScript: true, Publish: publish}
		out.PM, out.Lockfile, err = packageManager(dir, pkg.PackageManager)
		return out, err
	case d.Kind == KindStatic && d.Build: // next export without a build script
		d.Publish = publish
		return d, nil
	}
	if publish != "" {
		if _, err := inRepo(dir, publish, true); err != nil {
			return Detected{}, err
		}
		return Detected{Kind: KindStatic, Publish: publish}, nil
	}
	if d.Kind != KindStatic {
		// The root of anything else is source code: a site whose build script
		// was renamed must not start publishing it.
		return Detected{}, fmt.Errorf("%w: static site: package.json has no build script and the root is not a plain site (an index.html, no package.json, Dockerfile or other language's files); add a build script, or set publishPath to the directory to serve", validate.ErrInvalid)
	}
	return d, nil
}

// inRepo joins rel (checked by validate.RepoPath) to the checkout at dir and
// requires a directory, or a regular file, with no symlink on the way: the
// repo is attacker controlled, and a link would lead to the host's files.
func inRepo(dir, rel string, wantDir bool) (string, error) {
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		dir = filepath.Join(dir, part)
		fi, err := os.Lstat(dir)
		switch last := i == len(parts)-1; {
		case errors.Is(err, fs.ErrNotExist):
			return "", fmt.Errorf("%w: %s: not in the repo", validate.ErrInvalid, rel)
		case err != nil:
			return "", err
		case last && !wantDir && !fi.Mode().IsRegular():
			return "", fmt.Errorf("%w: %s: must be a regular file, not a symlink or a directory", validate.ErrInvalid, rel)
		case (!last || wantDir) && !fi.IsDir():
			return "", fmt.Errorf("%w: %s: must be a directory, with no symlink in the path", validate.ErrInvalid, rel)
		}
	}
	return dir, nil
}

// pmLockfiles are the lockfiles of each package manager.
var pmLockfiles = map[PM][]string{
	PMPnpm: {"pnpm-lock.yaml"},
	PMYarn: {"yarn.lock"}, PMYarnBerry: {"yarn.lock"},
	PMBun: {"bun.lock", "bun.lockb"},
	PMNpm: {"package-lock.json", "npm-shrinkwrap.json"},
}

// packageManager picks the PM from the packageManager field, else from
// lockfiles, else npm. lock reports whether the chosen PM's lockfile exists.
func packageManager(dir string, field *string) (pm PM, lock bool, err error) {
	if field != nil {
		m := packageManagerRe.FindStringSubmatch(*field)
		if m == nil {
			return "", false, fmt.Errorf("%w: package.json packageManager: must be name@x.y.z[+hash]", validate.ErrInvalid)
		}
		switch m[1] {
		case "npm", "pnpm", "bun":
			pm = PM(m[1])
		case "yarn":
			pm = PMYarn
			if major, _ := strconv.Atoi(m[2]); major >= 2 {
				pm = PMYarnBerry
			}
		default:
			return "", false, fmt.Errorf("%w: package.json packageManager: must be npm, pnpm, yarn or bun", validate.ErrInvalid)
		}
		return pm, anyRegular(dir, pmLockfiles[pm]), nil
	}
	for _, p := range []PM{PMPnpm, PMYarn, PMBun, PMNpm} {
		if anyRegular(dir, pmLockfiles[p]) {
			if p == PMYarn && isRegular(dir, ".yarnrc.yml") {
				p = PMYarnBerry
			}
			return p, true, nil
		}
	}
	return PMNpm, false, nil
}

func anyOf(f func(string) bool, names []string) bool {
	for _, n := range names {
		if f(n) {
			return true
		}
	}
	return false
}

func anyRegular(dir string, names []string) bool {
	return anyOf(func(n string) bool { return isRegular(dir, n) }, names)
}

// isRegular reports whether dir/name is a regular file, without following symlinks.
func isRegular(dir, name string) bool {
	fi, err := os.Lstat(filepath.Join(dir, name))
	return err == nil && fi.Mode().IsRegular()
}

// readCapped reads dir/name if it is a regular file of at most max bytes, without
// a byte order mark: npm accepts one in package.json.
// Symlinks and non-regular files are absent (ok false); a larger file is an
// error. The opened file is checked to be the one Lstat saw.
func readCapped(dir, name string, max int64) (data []byte, ok bool, err error) {
	p := filepath.Join(dir, name)
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, false, nil
	}
	tooBig := fmt.Errorf("%w: %s: larger than %d bytes", validate.ErrInvalid, name, max)
	if fi.Size() > max {
		return nil, false, tooBig
	}
	f, err := os.Open(p) //nolint:gosec // G304: name is a fixed hanrel filename inside the checkout; Lstat and SameFile keep it off symlinks.
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	if ofi, err := f.Stat(); err != nil || !os.SameFile(fi, ofi) {
		return nil, false, fmt.Errorf("%w: %s: changed while reading", validate.ErrInvalid, name)
	}
	data, err = io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > max {
		return nil, false, tooBig
	}
	return bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), true, nil
}
