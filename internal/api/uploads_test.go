package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

func tarball(t *testing.T, files ...string) string {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	w := tar.NewWriter(gz)
	for _, name := range files {
		if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(name)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, name)
	}
	if err := errors.Join(w.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// dirBuilder reads the uploaded directory while it builds.
type dirBuilder struct {
	deploy.Builder
	seen chan string
}

func (b dirBuilder) Build(ctx context.Context, r build.Request) (build.Result, error) {
	data, err := os.ReadFile(filepath.Join(r.Dir, "index.js"))
	if err != nil {
		return build.Result{}, err
	}
	b.seen <- string(data)
	res, err := b.Builder.Build(ctx, r)
	res.Commit = ""
	return res, err
}

// uploadsLeft lists what is in the build directory.
func (f fixture) uploadsLeft(t *testing.T) []string {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(f.d.DataDir, "builds", "*"))
	if err != nil {
		t.Fatal(err)
	}
	return left
}

type uploaded struct {
	Deploys []store.Deploy
	Host    string
}

func TestUploadPreviewAndProduction(t *testing.T) {
	f := setup(t)
	seen := make(chan string, 4)
	f.d.Builder = dirBuilder{f.d.Builder, seen}
	settled := make(chan string, 1)
	f.s.Settle = func(_ context.Context, p store.Project, deps []store.Deploy) {
		settled <- p.Name + " " + deps[0].Status
	}
	body := tarball(t, "index.js", "package.json")

	w := f.req(t, "POST", "/api/projects/alpha/uploads", f.tokA, body)
	var up uploaded
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &up) != nil || len(up.Deploys) != 1 {
		t.Fatalf("preview: %d %s", w.Code, w.Body)
	}
	dep := up.Deploys[0]
	if dep.PreviewID == "" || dep.Commit != "" || dep.Ref != "from a local directory by token "+f.tokAID || !strings.HasPrefix(up.Host, "alpha-git-local-token-") {
		t.Errorf("preview deploy %+v on %s", dep, up.Host)
	}
	if got := <-seen; got != "index.js" {
		t.Errorf("built %q", got)
	}
	if got := <-settled; got != "alpha live" {
		t.Errorf("settled %q", got)
	}
	f.s.wg.Wait()
	if got, err := f.st.GetDeploy(dep.ID); err != nil || got.Status != "live" || got.Commit != "" {
		t.Errorf("preview: %+v %v", got, err)
	}
	if left := f.uploadsLeft(t); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if live, err := f.st.LiveDeploy(f.depA.ServiceID); err != nil || live.ID != f.depA.ID {
		t.Errorf("a preview replaced production: %+v %v", live, err)
	}

	// The same person's next one goes to the same preview.
	w = f.req(t, "POST", "/api/projects/alpha/uploads?environment=preview", f.tokA, body)
	var again uploaded
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &again) != nil || again.Host != up.Host || again.Deploys[0].PreviewID != dep.PreviewID {
		t.Fatalf("second preview: %d %s", w.Code, w.Body)
	}
	<-seen
	<-settled

	w = f.req(t, "POST", "/api/projects/alpha/uploads?environment=production", f.tokA, body)
	var prod uploaded
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &prod) != nil || len(prod.Deploys) != 1 || prod.Deploys[0].PreviewID != "" || prod.Host != "" {
		t.Fatalf("production: %d %s", w.Code, w.Body)
	}
	<-seen
	f.s.wg.Wait()
	live, err := f.st.LiveDeploy(f.depA.ServiceID)
	if err != nil || live.ID != prod.Deploys[0].ID || !strings.HasPrefix(live.Ref, "from a local directory by ") {
		t.Fatalf("live: %+v %v", live, err)
	}

	// Rolling back to it needs no directory.
	if w := f.req(t, "POST", "/api/deploys/"+f.depA.ID+"/rollback", f.tokA, ""); w.Code != 202 {
		t.Fatalf("rollback away: %d %s", w.Code, w.Body)
	}
	f.s.wg.Wait()
	if w := f.req(t, "POST", "/api/deploys/"+live.ID+"/rollback", f.tokA, ""); w.Code != 202 {
		t.Fatalf("rollback to the upload: %d %s", w.Code, w.Body)
	}
	f.s.wg.Wait()
	if back, err := f.st.LiveDeploy(f.depA.ServiceID); err != nil || back.Image != live.Image || back.Ref != live.Ref {
		t.Errorf("rolled back to %+v %v", back, err)
	}
	if w := f.req(t, "GET", "/api/audit", f.tokA, ""); strings.Count(w.Body.String(), `"deploys:upload"`) != 3 || !strings.Contains(w.Body.String(), "alpha environment=production deploys="+prod.Deploys[0].ID) {
		t.Errorf("audit: %s", w.Body)
	}
}

// failReader fails the test when the body is read.
type failReader struct{ t *testing.T }

func (r failReader) Read([]byte) (int, error) {
	r.t.Error("read the body of a request that is not allowed")
	return 0, io.EOF
}

func TestUploadRights(t *testing.T) {
	f := setup(t)
	var limited struct{ Token string }
	w := f.req(t, "POST", "/api/tokens", f.tokA, `{"actions":["projects:read","deploys:create","deploys:read"]}`)
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &limited) != nil {
		t.Fatalf("token: %d %s", w.Code, w.Body)
	}
	for name, tc := range map[string]struct {
		path, token string
		code        int
	}{
		"no token":                        {"/api/projects/alpha/uploads", "", 401},
		"a token that may only deploy":    {"/api/projects/alpha/uploads", limited.Token, 403},
		"another team":                    {"/api/projects/alpha/uploads", f.tokB, 404},
		"another project":                 {"/api/projects/" + f.a2.Name + "/uploads", f.tokScop, 404},
		"no such project":                 {"/api/projects/nope/uploads", f.tokA, 404},
		"no such route":                   {"/api/projects/alpha/x/uploads", f.tokA, 403},
		"no such environment":             {"/api/projects/alpha/uploads?environment=staging", f.tokA, 400},
		"one service of a preview":        {"/api/projects/alpha/uploads?service=web", f.tokA, 400},
		"production of another team":      {"/api/projects/alpha/uploads?environment=production", f.tokB, 404},
		"production with a deploy token":  {"/api/projects/alpha/uploads?environment=production", limited.Token, 403},
		"production of another's project": {"/api/projects/" + f.a2.Name + "/uploads?environment=production", f.tokScop, 404},
	} {
		if code := f.reqBody(t, "POST", tc.path, tc.token, failReader{t}); code != tc.code {
			t.Errorf("%s: %d, want %d", name, code, tc.code)
		}
	}

	// Rights that end while the upload runs end it.
	body := tarball(t, "index.js")
	revoke := &hookReader{r: strings.NewReader(body), hook: func() {
		if err := f.st.RevokeToken(store.DefaultTeam, "", f.tokAID); err != nil {
			t.Error(err)
		}
	}}
	if code := f.reqBody(t, "POST", "/api/projects/alpha/uploads?environment=production", f.tokA, revoke); code != 401 {
		t.Errorf("revoked while uploading: %d", code)
	}
	if live, err := f.st.LiveDeploy(f.depA.ServiceID); err != nil || live.ID != f.depA.ID || len(f.uploadsLeft(t)) != 0 {
		t.Errorf("live %+v %v, left %v", live, err, f.uploadsLeft(t))
	}
}

// hookReader calls hook once, at the first read.
type hookReader struct {
	r    io.Reader
	hook func()
}

func (h *hookReader) Read(p []byte) (int, error) {
	if h.hook != nil {
		h.hook()
		h.hook = nil
	}
	return h.r.Read(p)
}

func TestUploadRefused(t *testing.T) {
	f := setup(t)
	before, err := f.st.ListDeploys(f.a.ID, "", -1)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		body io.Reader
		code int
	}{
		"not an archive": {strings.NewReader("hello"), 400},
		"outside":        {strings.NewReader(tarball(t, "../x")), 400},
		"cut off":        {strings.NewReader(tarball(t, "index.js")[:60]), 400},
		"empty":          {strings.NewReader(""), 400},
	} {
		if code := f.reqBody(t, "POST", "/api/projects/alpha/uploads", f.tokA, tc.body); code != tc.code {
			t.Errorf("%s: %d, want %d", name, code, tc.code)
		}
	}
	r := httptest.NewRequest("POST", "/api/projects/alpha/uploads", failReader{t})
	r.ContentLength = build.MaxUpload + 1
	r.Header.Set("Authorization", "Bearer "+f.tokA)
	w := httptest.NewRecorder()
	if f.s.ServeHTTP(w, r); w.Code != 413 {
		t.Errorf("too large: %d %s", w.Code, w.Body)
	}
	// One team never takes every place, and the box has only so many.
	for i, want := range []string{"", "", "your team"} {
		if why := f.s.takeUpload("t1"); !strings.HasPrefix(why, want) || (want == "") != (why == "") {
			t.Errorf("place %d of t1: %q", i+1, why)
		}
	}
	upload := func(token string) int {
		return f.reqBody(t, "POST", "/api/projects/alpha/uploads", token, strings.NewReader("not an archive"))
	}
	if code := upload(f.tokA); code != 400 { // it got a place, and gave it back
		t.Errorf("another team while t1 has two: %d", code)
	}
	for range 2 {
		if why := f.s.takeUpload("t2"); why != "" {
			t.Errorf("t2 got no place: %s", why)
		}
	}
	if code := f.reqBody(t, "POST", "/api/projects/alpha/uploads", f.tokA, failReader{t}); code != 429 {
		t.Errorf("busy box: %d", code)
	}
	for _, team := range []string{"t1", "t1", "t2", "t2"} {
		f.s.endUpload(team)
	}
	if code := upload(f.tokA); code != 400 {
		t.Errorf("after they ended: %d", code)
	}
	after, err := f.st.ListDeploys(f.a.ID, "", -1)
	if err != nil || len(after) != len(before) || len(f.uploadsLeft(t)) != 0 || len(f.s.uploads) != 0 {
		t.Errorf("%d deploys, before %d (%v); left %v, %d places taken", len(after), len(before), err, f.uploadsLeft(t), len(f.s.uploads))
	}
}

// A client that sends too little, or nothing, loses its place, and learns no
// address of the box.
func TestSlowUpload(t *testing.T) {
	window, minimum := uploadWindow, uploadMinimum
	uploadWindow, uploadMinimum = 50*time.Millisecond, 1<<20
	t.Cleanup(func() { uploadWindow, uploadMinimum = window, minimum })
	f := setup(t)
	srv := httptest.NewServer(f.s)
	defer srv.Close()
	for name, body := range map[string]func(w io.Writer){
		"nothing": func(io.Writer) {}, // the client waits for an answer, and must get one
		"drops": func(w io.Writer) {
			for range 200 {
				if _, err := w.Write([]byte{0x1f}); err != nil {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		},
	} {
		r, w := io.Pipe()
		go body(w)
		req, err := http.NewRequest("POST", srv.URL+"/api/projects/alpha/uploads", r)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+f.tokA)
		resp, err := http.DefaultClient.Do(req)
		_ = w.Close()
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if name == "nothing" && (resp.StatusCode != 408 || strings.Contains(string(b), "127.0.0.1")) {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
		if resp.StatusCode < 400 || strings.Contains(string(b), "tcp") {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	if len(f.s.uploads) != 0 || len(f.uploadsLeft(t)) != 0 {
		t.Errorf("places %v, left %v", f.s.uploads, f.uploadsLeft(t))
	}
}

// stuckBuilder builds until it is told to stop, and notes whether the uploaded
// directory was still there then.
type stuckBuilder struct {
	deploy.Builder
	started chan string
	kept    chan bool
}

func (b stuckBuilder) Build(ctx context.Context, r build.Request) (build.Result, error) {
	b.started <- r.Dir
	<-ctx.Done()
	_, err := os.Stat(filepath.Join(r.Dir, "index.js"))
	b.kept <- err == nil
	return build.Result{}, ctx.Err()
}

// A deleted project takes its uploads with it: those being built, to a preview
// and to production, and one still being sent.
func TestDeleteProjectWithUploads(t *testing.T) {
	const uploads = "/api/projects/alpha/uploads"
	remove := func(t *testing.T, f fixture) {
		t.Helper()
		if w := f.req(t, "DELETE", "/api/projects/alpha?confirm=alpha", f.tokA, ""); w.Code != 202 {
			t.Errorf("delete: %d %s", w.Code, w.Body)
		}
	}
	gone := func(t *testing.T, f fixture, ids []string) {
		t.Helper()
		f.s.Wait()
		f.s.Data.Wait()
		if p, err := f.st.ProjectByID(f.a.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("still there: %v %q", err, p.DeleteError)
		}
		if got := mentions(t, f, ids); len(got) != 0 {
			t.Errorf("rows left: %v", got)
		}
		if got := files(t, f.d.DataDir, ids); len(got) != 0 {
			t.Errorf("files left: %v", got)
		}
		if got := f.uploadsLeft(t); len(got) != 0 || len(f.s.uploads) != 0 {
			t.Errorf("left %v, %d places taken", got, len(f.s.uploads))
		}
	}

	t.Run("building", func(t *testing.T) {
		f, r, dr := deletable(t)
		b := stuckBuilder{f.d.Builder, make(chan string, 2), make(chan bool, 2)}
		f.d.Builder = b
		ids := []string{f.a.ID}
		for _, env := range []string{"preview", "production"} {
			w := f.req(t, "POST", uploads+"?environment="+env, f.tokA, tarball(t, "index.js"))
			var up uploaded
			if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &up) != nil || len(up.Deploys) != 1 {
				t.Fatalf("%s: %d %s", env, w.Code, w.Body)
			}
			ids = append(ids, up.Deploys[0].ID)
			if pv := up.Deploys[0].PreviewID; pv != "" {
				ids = append(ids, pv)
			}
			if dir := <-b.started; dir == "" {
				t.Fatal("no directory to build")
			}
		}
		if len(f.uploadsLeft(t)) != 2 || len(ids) != 4 {
			t.Fatalf("the test sees too little: %v %v", f.uploadsLeft(t), ids)
		}
		remove(t, f)
		for range 2 {
			if !<-b.kept {
				t.Error("the directory went while it was being built")
			}
		}
		gone(t, f, ids)
		if got := onDocker(t, r, dr, ids); len(got) != 0 {
			t.Errorf("left in Docker: %v", got)
		}
	})

	t.Run("being sent", func(t *testing.T) {
		f, _, _ := deletable(t)
		body := &hookReader{r: strings.NewReader(tarball(t, "index.js")), hook: func() {
			remove(t, f)
			f.s.Wait()
		}}
		if code := f.reqBody(t, "POST", uploads, f.tokA, body); code != 404 {
			t.Errorf("an upload to a project that went meanwhile: %d", code)
		}
		gone(t, f, []string{f.a.ID})
	})

	t.Run("in as it begins", func(t *testing.T) {
		f, _, _ := deletable(t)
		body := &hookReader{r: strings.NewReader(tarball(t, "index.js")), hook: func() {
			if _, err := raw(t, f).Exec(`UPDATE projects SET deleting = 1 WHERE id = ?`, f.a.ID); err != nil {
				t.Error(err)
			}
		}}
		if code := f.reqBody(t, "POST", uploads, f.tokA, body); code != 409 {
			t.Errorf("an upload to a project being deleted: %d", code)
		}
		// And when it begins after the handler looked.
		_, err := f.d.PreparePreview(t.Context(), f.a.ID, deploy.PreviewDeploy{Upload: &deploy.Upload{Dir: t.TempDir(), Who: "x", WhoID: "u_1"}})
		w := httptest.NewRecorder()
		if writeFailed(w, "prepare upload", err); w.Code != 409 {
			t.Errorf("prepare: %v: %d %s", err, w.Code, w.Body)
		}
		if got := f.uploadsLeft(t); len(got) != 0 || len(f.s.uploads) != 0 {
			t.Errorf("left %v, %d places taken", got, len(f.s.uploads))
		}
	})
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(b []byte) (int, error) { return f(b) }

// On a low disk an upload is refused before a byte of it is read, and one that is
// coming in is cut off, like a build: a preview's under the floor, production's
// under half of it. Nothing of it stays on the disk.
func TestUploadOnALowDisk(t *testing.T) {
	f := setup(t)
	free := uint64(50)
	f.d.DiskFloor, f.d.DiskFree = 100, func() (deploy.DiskSpace, error) { return deploy.DiskSpace{Free: free}, nil }
	send := func(query, tok string, body io.Reader) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/projects/alpha/uploads"+query, body)
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		f.s.ServeHTTP(w, r)
		return w
	}
	unread := readerFunc(func([]byte) (int, error) { t.Error("the body is read"); return 0, io.EOF })
	if w := send("", f.tokA, unread); w.Code != 503 || !strings.Contains(w.Body.String(), deploy.ErrDiskLow.Error()) {
		t.Fatalf("low: %d %s", w.Code, w.Body)
	}
	if w := send("", f.tokB, unread); w.Code != 404 { // another team learns nothing of the project
		t.Fatalf("another team: %d %s", w.Code, w.Body)
	}
	for _, c := range []struct {
		query string
		left  uint64
		code  int
	}{{"", 60, 503}, {"?environment=production", 60, 202}, {"?environment=production", 40, 503}} {
		free = 1000
		f.d.DiskLow()
		body, looked := strings.NewReader(tarball(t, "index.js", "package.json")), false
		w := send(c.query, f.tokA, readerFunc(func(b []byte) (int, error) {
			if !looked {
				looked = true
				free = c.left
				f.d.CheckDisk(t.Context())
				if c.code == 202 {
					free = 1000 // for the build after it
				}
			}
			return body.Read(b[:min(len(b), 16)])
		}))
		if w.Code != c.code {
			t.Errorf("%q at %d: %d %s, want %d", c.query, c.left, w.Code, w.Body, c.code)
		}
		f.s.wg.Wait()
		if left := f.uploadsLeft(t); len(left) != 0 {
			t.Errorf("%q at %d: left behind %v", c.query, c.left, left)
		}
	}
}
