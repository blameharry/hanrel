package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"

	"github.com/blameharry/hanrel/internal/blueprint"
	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/store"
)

// deployDir uploads dir and deploys it, to a preview unless prod.
func (c *client) deployDir(project, dir, service string, prod, wait bool) error {
	files, err := uploadFiles(dir, func(note string) { _, _ = fmt.Fprintln(c.errOut, note) })
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("nothing to upload in %s", dir)
	}
	q := url.Values{}
	if prod {
		q.Set("environment", store.EnvProduction)
	}
	if service != "" {
		q.Set("service", service)
	}
	// Streamed: neither side holds the archive in memory.
	r, w := io.Pipe()
	packed := make(chan error, 1)
	go func() {
		err := packUpload(w, dir, files)
		_ = w.CloseWithError(err)
		packed <- err
	}()
	resp, err := c.send("POST", projectPath(project, "")+"/uploads?"+q.Encode(), "application/gzip", r)
	_ = r.CloseWithError(errStopped) // the server may answer before it has read everything
	if perr := <-packed; perr != nil && !errors.Is(perr, errStopped) && !errors.Is(perr, io.ErrClosedPipe) {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return perr // the reason, where err only says that the request broke
	}
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	var res struct {
		Deploys []store.Deploy
		Host    string
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return err
	}
	if res.Host != "" {
		_, _ = fmt.Fprintf(c.errOut, "preview: %s\n", res.Host)
	}
	return c.follow(res.Deploys, wait)
}

var errStopped = errors.New("upload stopped")

// uploadFiles names the files of dir to upload, relative to it: what git would
// track there (.gitignore as git reads it, in a directory that is no repo as
// well), without what the root's .dockerignore leaves out, and never what
// build.NeverUploaded names. note tells the user what they may miss.
func uploadFiles(dir string, note func(string)) ([]string, error) {
	if fi, err := os.Stat(dir); err != nil { //nolint:gosec // G703: the user's own directory, named on their command line
		return nil, err
	} else if !fi.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	names, err := gitFiles(dir)
	if err != nil {
		return nil, err
	}
	ignored, err := dockerIgnore(dir)
	if err != nil {
		return nil, err
	}
	var files, secret []string
	var packages, dockerignored int
	for _, name := range names {
		if build.NeverUploaded(name) {
			if strings.HasPrefix(strings.ToLower(path.Base(name)), ".env") {
				secret = append(secret, name)
			} else {
				packages++
			}
			continue
		}
		fi, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(name))) //nolint:gosec // G703: the user's own directory, named on their command line
		if errors.Is(err, fs.ErrNotExist) {
			continue // tracked, but deleted
		}
		if err != nil {
			return nil, err
		}
		if fi.IsDir() {
			note("left out " + strings.TrimSuffix(name, "/") + ": a git repository of its own")
			continue
		}
		if !neededByBuild(name) {
			if skip, err := ignored(name); err != nil {
				return nil, fmt.Errorf(".dockerignore: %w", err)
			} else if skip {
				dockerignored++
				continue
			}
		}
		files = append(files, name)
	}
	if packages > 0 {
		note(fmt.Sprintf("left out %d files in node_modules: the build installs its own", packages))
	}
	if dockerignored > 0 {
		note(fmt.Sprintf("left out %d files that .dockerignore names", dockerignored))
	}
	if len(secret) > 0 {
		note("left out " + strings.Join(secret, ", ") + ": set the values with hanrel env set")
	}
	return files, nil
}

// neededByBuild are files a .dockerignore keeps out of the image but not away
// from the build, as with docker build.
func neededByBuild(name string) bool {
	base := path.Base(name)
	return name == blueprint.Name || strings.HasPrefix(base, "Dockerfile") || strings.HasSuffix(base, ".Dockerfile") || strings.HasSuffix(base, ".dockerignore")
}

func dockerIgnore(dir string) (func(name string) (bool, error), error) {
	f, err := os.Open(filepath.Join(dir, ".dockerignore")) //nolint:gosec // G304: the user's own directory
	if errors.Is(err, fs.ErrNotExist) {
		return func(string) (bool, error) { return false, nil }, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	patterns, err := ignorefile.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf(".dockerignore: %w", err)
	}
	m, err := patternmatcher.New(patterns)
	if err != nil {
		return nil, fmt.Errorf(".dockerignore: %w", err)
	}
	return m.MatchesOrParentMatches, nil
}

// gitFiles lists the files below dir that git tracks or would add. In a
// directory that is no repo it asks with an empty one from elsewhere.
func gitFiles(dir string) ([]string, error) {
	args := []string{"ls-files", "-z", "--cached", "--others", "--exclude-standard"}
	if _, err := gitOut(dir, "rev-parse", "--is-inside-work-tree"); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, errors.New("deploy --dir needs git, to read .gitignore")
		}
		tmp, err := os.MkdirTemp("", "hanrel-deploy-")
		if err != nil {
			return nil, err
		}
		defer func() { _ = os.RemoveAll(tmp) }()
		if _, err := gitOut(tmp, "init", "-q", "--bare", "."); err != nil {
			return nil, err
		}
		args = append([]string{"--git-dir=" + tmp, "--work-tree=."}, args...)
	}
	out, err := gitOut(dir, args...)
	if err != nil {
		return nil, err
	}
	names := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	names = slices.DeleteFunc(names, func(n string) bool { return n == "" })
	slices.Sort(names)
	return slices.Compact(names), nil // a merge conflict lists a file more than once
}

func gitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...) //nolint:gosec // G204: fixed binary, no shell, literals and a temp dir
	cmd.Dir = dir
	// GIT_DIR and the like (set in a hook) would name another repository.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") })
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git: %w: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	return string(out), nil
}

// packUpload writes files of dir to w as a tar.gz. It holds no owner, time or
// path of this machine.
func packUpload(w io.Writer, dir string, files []string) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, name := range files {
		if err := packFile(tw, dir, name); err != nil {
			return err
		}
	}
	return errors.Join(tw.Close(), gz.Close())
}

func packFile(tw *tar.Writer, dir, name string) error {
	p := filepath.Join(dir, filepath.FromSlash(name))
	fi, err := os.Lstat(p) //nolint:gosec // G703: the user's own directory, named on their command line
	if err != nil {
		return err
	}
	h := tar.Header{Name: name, Mode: 0o644, Typeflag: tar.TypeReg, Size: fi.Size()}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		to, err := os.Readlink(p)
		if err != nil {
			return err
		}
		h.Typeflag, h.Linkname, h.Size = tar.TypeSymlink, filepath.ToSlash(to), 0
		return tw.WriteHeader(&h)
	case !fi.Mode().IsRegular():
		return fmt.Errorf("%s is no file, directory or symlink; leave it out with .gitignore", name)
	case fi.Mode()&0o100 != 0:
		h.Mode = 0o755
	}
	f, err := os.Open(p) //nolint:gosec // G304: a file git listed in the user's own directory
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := tw.WriteHeader(&h); err != nil {
		return err
	}
	if _, err := io.CopyN(tw, f, h.Size); err != nil {
		return fmt.Errorf("%s: changed while it was read: %w", name, err)
	}
	return nil
}
