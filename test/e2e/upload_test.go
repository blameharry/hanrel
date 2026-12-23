//go:build integration

package e2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/store"
)

// upload sends the files of root to h, with "version=" in server.js replaced.
func (h harness) upload(t *testing.T, root, version, query string) (deps []store.Deploy, host string) {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	w := tar.NewWriter(gz)
	err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		data, err := os.ReadFile(p) //nolint:gosec // G304: the test's own testdata
		if err != nil {
			return err
		}
		data = bytes.Replace(data, []byte("`version="), []byte("`"+version+" version="), 1)
		name, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if err := w.WriteHeader(&tar.Header{Name: filepath.ToSlash(name), Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	})
	if err := errors.Join(err, w.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest("POST", h.api+"/api/projects/"+project+"/uploads"+query, &b)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+h.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Deploys []store.Deploy
		Host    string
		Error   string
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusAccepted || len(out.Deploys) != 1 {
		t.Fatalf("upload: %s %+v %v", resp.Status, out, err)
	}
	return out.Deploys, out.Host
}

// A directory deploys without git: to a preview, to production, and back by a
// rollback, with nothing of it left on the box.
func TestDeployDirectory(t *testing.T) {
	dir := t.TempDir()
	h, stopServe := startServe(t, dir)
	t.Cleanup(func() { _ = stopServe() })
	// The project's repo is never fetched: there is none.
	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": filepath.Join(dir, "no-such-repo"), "port": 3000}, &p)
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { _ = stopServe() })
	h.setEnv(t, "VERSION", "prod")
	h.call(t, "PUT", "/api/projects/"+project+"/env/VERSION?environment=preview", map[string]string{"value": "pv"}, nil)
	h.call(t, "PATCH", "/api/projects/"+project+"/services/web", map[string]any{"diskPath": "/data"}, nil)
	src := filepath.Join("testdata", "app")

	settled := func(dep store.Deploy) store.Deploy {
		t.Helper()
		if dep = h.settle(t, dep); dep.Status != "live" {
			t.Fatalf("deploy %s: %s\n%s", dep.Status, dep.Error, h.text(t, "/api/deploys/"+dep.ID+"/logs?type=build"))
		}
		if dep.Commit != "" || !strings.HasPrefix(dep.Ref, "from a local directory by ") {
			t.Errorf("deploy names ref %q, commit %q", dep.Ref, dep.Commit)
		}
		return dep
	}
	deps, pvHost := h.upload(t, src, "one", "")
	settled(deps[0])
	if code, body := h.getHost(t, pvHost); code != 200 || body != "one version=pv" {
		t.Fatalf("preview on %s = %d %q", pvHost, code, body)
	}
	if code, body, _ := h.get(); code == 200 {
		t.Fatalf("a preview reached production: %q", body)
	}

	first, _ := h.upload(t, src, "two", "?environment=production")
	settled(first[0])
	expectVersion(t, h, "two version=prod")
	second, _ := h.upload(t, src, "three", "?environment=production")
	settled(second[0])
	expectVersion(t, h, "three version=prod")
	var back store.Deploy
	h.call(t, "POST", "/api/deploys/"+first[0].ID+"/rollback", nil, &back)
	settled(back)
	expectVersion(t, h, "two version=prod")

	// Closed by hand, the preview goes with its disk, and production stays.
	marks := []string{deps[0].PreviewID, deps[0].ID}
	if had := things(t, marks); len(had) < 4 { // container, image, disk, network
		t.Fatalf("the test sees too little: %v", had)
	}
	h.call(t, "DELETE", "/api/projects/"+project+"/previews/"+deps[0].PreviewID, nil, nil)
	for end := time.Now().Add(time.Minute); len(things(t, marks)) > 0; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("left in Docker: %v", things(t, marks))
		}
	}
	if code, body := h.getHost(t, pvHost); code == 200 {
		t.Errorf("the closed preview answers %q", body)
	}
	expectVersion(t, h, "two version=prod")

	if left, err := os.ReadDir(filepath.Join(dir, "builds")); err != nil || len(left) != 0 {
		t.Errorf("left on the box: %v %v", left, err)
	}
}
