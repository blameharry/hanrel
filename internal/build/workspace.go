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

	"github.com/blameharry/hanrel/internal/validate"
)

const (
	maxManifest      = 1 << 20
	maxLockfile      = 32 << 20
	maxManifests     = 5000
	maxWorkspaceWalk = 500_000 // entries looked at
)

// lockfiles and manifests are what a package manager reads to install.
var (
	lockfiles = []string{"package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "yarn.lock", "bun.lock", "bun.lockb"}
	manifests = []string{"package.json", "pnpm-workspace.yaml", ".npmrc", ".yarnrc", ".yarnrc.yml", ".pnpmfile.cjs"}
)

// workspaceOf returns the directory, relative to the repo, of the workspace
// the app in rootDir (checked by inRepo) installs from: the closest one above
// it, unless the app has a lockfile of its own. ok is false when there is none.
func workspaceOf(repo, rootDir string) (rel string, ok bool, err error) {
	if anyRegular(filepath.Join(repo, filepath.FromSlash(rootDir)), lockfiles) {
		return "", false, nil
	}
	for rel = path.Dir(rootDir); ; rel = path.Dir(rel) {
		dir := filepath.Join(repo, filepath.FromSlash(rel))
		if isRegular(dir, "pnpm-workspace.yaml") {
			return rel, true, nil
		}
		raw, found, err := readCapped(dir, "package.json", maxPackageJSON)
		if err != nil {
			return "", false, err
		}
		var pkg struct {
			Workspaces json.RawMessage `json:"workspaces"`
		}
		if found && json.Unmarshal(raw, &pkg) == nil && len(pkg.Workspaces) > 0 && string(pkg.Workspaces) != "null" {
			return rel, true, nil
		}
		if rel == "." {
			return "", false, nil
		}
	}
}

// inWorkspace makes d, a Next.js app in rootDir, build from its workspace if it
// is in one: it returns the new build context and d with AppDir and the
// workspace's package manager.
func inWorkspace(repo, src, rootDir string, d Detected) (string, Detected, error) {
	rel, ok, err := workspaceOf(repo, rootDir)
	if err != nil || !ok {
		return src, d, err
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
	d.AppDir = filepath.ToSlash(d.AppDir)
	return src, d, nil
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
			if slices.Contains([]string{".git", "node_modules", ".next"}, e.Name()) {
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
