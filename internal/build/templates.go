package build

import (
	"bytes"
	"embed"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"

	"github.com/blameharry/hanrel/internal/validate"
)

// templateFS holds the Dockerfile templates (*.tmpl) and the files the
// "hanrel" named build context carries (everything else, minus tests).
//
//go:embed templates
var templateFS embed.FS

var (
	dockerfiles = template.Must(template.ParseFS(templateFS, "templates/*.tmpl"))
	hexRe       = regexp.MustCompile(`^[0-9a-f]{1,128}$`)
)

// maxDockerignore caps the repo .dockerignore hanrel appends to its own.
const maxDockerignore = 64 << 10

// pmPlan is how one package manager installs and runs scripts in nodeImage.
type pmPlan struct {
	cacheTarget string
	corepack    bool
	env         string // extra ENV pairs, leading space
	install     [2]string
	setup       string // RUN in later stages so the PM binary exists there too
}

// pmPlans: install[0] is the frozen install (lockfile present), install[1]
// the install without one.
var pmPlans = map[PM]pmPlan{
	PMNpm: {cacheTarget: "/root/.npm", install: [2]string{"npm ci", "npm install"}},
	// pnpm alone asks the registry for a package of the workspace, unless the
	// dependency says workspace: or this option is set. A lockfile has settled it.
	PMPnpm: {cacheTarget: "/pnpm-store", corepack: true, env: " npm_config_store_dir=/pnpm-store", setup: "corepack enable", install: [2]string{"corepack enable && pnpm install --frozen-lockfile", "corepack enable && pnpm install --link-workspace-packages"}},
	PMYarn: {cacheTarget: "/usr/local/share/.cache/yarn", corepack: true, setup: "corepack enable", install: [2]string{"corepack enable && yarn install --frozen-lockfile", "corepack enable && yarn install"}},
	// node_modules linker: the run stage copies node_modules, and PnP keeps
	// packages in the global cache, which is a cache mount, not a layer.
	PMYarnBerry: {cacheTarget: "/root/.yarn/berry/cache", corepack: true, env: " YARN_NODE_LINKER=node-modules YARN_ENABLE_GLOBAL_CACHE=true", setup: "corepack enable", install: [2]string{"corepack enable && yarn install --immutable", "corepack enable && yarn install"}},
	// bun comes from its GitHub release zip, checked against bunSHA256 in a
	// separate stage (the "bun" template); pnpm and yarn come through
	// corepack, which verifies the npm registry signatures itself.
	PMBun: {cacheTarget: "/root/.bun/install/cache", install: [2]string{"bun install --frozen-lockfile", "bun install"}},
}

// renderDockerfile renders the template for d. secretKeys are sorted env keys (validated).
func renderDockerfile(d Detected, cacheKey string, secretKeys []string) ([]byte, error) {
	if !cacheKeyRe.MatchString(cacheKey) {
		return nil, fmt.Errorf("%w: cache key: must match [a-z0-9_-]{1,64}", validate.ErrInvalid)
	}
	for _, k := range secretKeys {
		if err := validate.EnvKey(k); err != nil {
			return nil, err
		}
	}
	if d.Publish != "" {
		if err := validate.RepoPath(d.Publish); err != nil {
			return nil, err
		}
	}
	appDir := ""
	if d.AppDir != "" {
		if err := validate.RepoPath(d.AppDir); err != nil {
			return nil, err
		}
		appDir = "/" + d.AppDir
	}
	var name string
	switch {
	case d.Kind == KindNext:
		name = "next.Dockerfile.tmpl"
	case d.Kind == KindFunctions:
		name = "functions.Dockerfile.tmpl"
	case d.Kind == KindStatic && !d.Build:
		// Plain static: no package manager, no node stage.
		var buf bytes.Buffer
		err := dockerfiles.ExecuteTemplate(&buf, "static.Dockerfile.tmpl", map[string]any{"Nginx": nginxImage, "Publish": d.Publish})
		return buf.Bytes(), err
	case d.Kind == KindStatic:
		name = "static.Dockerfile.tmpl"
	default:
		return nil, fmt.Errorf("no hanrel template for %s", d.Kind)
	}
	p, ok := pmPlans[d.PM]
	if !ok && (d.Kind != KindFunctions || d.PM != "") { // api/ alone needs no package.json
		return nil, fmt.Errorf("%w: package manager %q", validate.ErrInvalid, d.PM)
	}
	install := p.install[0]
	if !d.Lockfile {
		install = p.install[1]
	}
	buildCmd := string(d.PM) + " run build"
	if d.PM == PMYarnBerry {
		buildCmd = "yarn run build"
	}
	if !d.HasBuildScript {
		// Only Next (standalone or output: "export") gets here without a build script.
		buildCmd = "node node_modules/next/dist/bin/next build"
		if appDir != "" { // where next is depends on the package manager
			buildCmd = `node "$(node -p 'require.resolve("next/dist/bin/next")')" build`
		}
	}
	var buf bytes.Buffer
	err := dockerfiles.ExecuteTemplate(&buf, name, map[string]any{
		"Image": nodeImage, "CacheKey": cacheKey, "PM": d.PM, "Workspace": d.Workspace, "App": appDir, "Branches": d.Branches, "CacheTarget": p.cacheTarget,
		"Corepack": p.corepack, "PMEnv": p.env, "Install": install, "Setup": p.setup,
		"BuildCmd": buildCmd, "Secrets": secretKeys, "Build": d.Build, "Publish": d.Publish, "Nginx": nginxImage,
		"Bun": d.PM == PMBun, "Alpine": alpineImage, "BunVersion": bunVersion, "BunAMD64": bunSHA256["amd64"], "BunARM64": bunSHA256["arm64"],
		"EsbuildVersion": esbuildVersion, "EsbuildAMD64": esbuildSHA256["amd64"], "EsbuildARM64": esbuildSHA256["arm64"],
	})
	return buf.Bytes(), err
}

// writeGenerated writes Dockerfile, Dockerfile.dockerignore and the "hanrel" named context dir into work; returns the Dockerfile path and the extra buildx args (--build-context hanrel=<dir>, --build-arg HANREL_SECRETS_HASH=<hash>).
func writeGenerated(work, src string, d Detected, r Request) (dockerfile string, extra []string, err error) {
	if !hexRe.MatchString(r.SecretsHash) {
		return "", nil, fmt.Errorf("%w: secrets hash: must be hex", validate.ErrInvalid)
	}
	df, err := renderDockerfile(d, r.CacheKey, slices.Sorted(maps.Keys(r.Env)))
	if err != nil {
		return "", nil, err
	}
	// buildx reads <Dockerfile>.dockerignore in place of the repo's, so the
	// repo's own rules are appended to hanrel's, never replacing them. A
	// non-regular .dockerignore is skipped (readCapped: no symlinks); an
	// oversized one is skipped with a log line.
	ignore := []byte(".git\nnode_modules\n.next\n")
	if d.Workspace {
		ignore = append(ignore, "**/node_modules\n**/.next\n"...)
	}
	own, ok, err := readCapped(src, ".dockerignore", maxDockerignore)
	switch {
	case err != nil:
		if r.Log != nil {
			_, _ = fmt.Fprintf(r.Log, "hanrel: ignoring .dockerignore: %v\n", err)
		}
	case ok:
		ignore = append(ignore, own...)
		if len(own) > 0 && own[len(own)-1] != '\n' {
			ignore = append(ignore, '\n')
		}
	}
	ctxDir := filepath.Join(work, "hanrel")
	if err := os.Mkdir(ctxDir, 0o700); err != nil {
		return "", nil, err
	}
	files, err := fs.Glob(templateFS, "templates/*")
	if err != nil {
		return "", nil, err
	}
	for _, f := range files {
		if strings.HasSuffix(f, ".tmpl") || strings.Contains(f, ".test.") {
			continue
		}
		data, err := templateFS.ReadFile(f)
		if err != nil {
			return "", nil, err
		}
		if err := os.WriteFile(filepath.Join(ctxDir, path.Base(f)), data, 0o600); err != nil {
			return "", nil, err
		}
	}
	if d.Workspace {
		if err := copyManifests(src, filepath.Join(ctxDir, "manifests")); err != nil {
			return "", nil, err
		}
	}
	dockerfile = filepath.Join(work, "Dockerfile")
	if err := os.WriteFile(dockerfile, df, 0o600); err != nil {
		return "", nil, err
	}
	if err := os.WriteFile(dockerfile+".dockerignore", ignore, 0o600); err != nil {
		return "", nil, err
	}
	extra = []string{"--build-context", "hanrel=" + ctxDir, "--build-arg", "HANREL_SECRETS_HASH=" + r.SecretsHash}
	if d.Kind == KindFunctions {
		extra = append(extra, "--label", functionsLabel(filepath.Join(src, filepath.FromSlash(d.AppDir), "api")))
	}
	return dockerfile, extra, nil
}
