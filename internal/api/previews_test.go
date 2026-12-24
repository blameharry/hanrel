package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

func (f fixture) previewOf(t *testing.T, p store.Project, branch string) store.Preview {
	t.Helper()
	deps, err := f.d.PreparePreview(t.Context(), p.ID, deploy.PreviewDeploy{Preview: store.Preview{Branch: branch}, SHA: strings.Repeat("a", 40)})
	if err != nil {
		t.Fatal(err)
	}
	for _, dep := range deps {
		if _, err := f.d.Execute(t.Context(), dep); err != nil {
			t.Fatal(err)
		}
	}
	return f.pv(t, deps[0].PreviewID)
}

func (f fixture) pv(t *testing.T, id string) store.Preview {
	t.Helper()
	pv, err := f.st.PreviewByID(id)
	if err != nil {
		t.Fatal(err)
	}
	return pv
}

// Closing a preview by hand takes everything of it, a build of an upload
// included, and nothing of anything else. A push makes it again.
func TestClosePreview(t *testing.T) {
	f, r, dr := deletable(t)
	member := f.user(t, "member@example.test", store.DefaultTeam, store.RoleMember)
	full(t, f, f.a)
	branch, err := f.st.PreviewByBranch(f.a.ID, "feature")
	if err != nil {
		t.Fatal(err)
	}
	data := func(id string) int {
		return len(pairs(t, f, `SELECT id, id FROM preview_databases WHERE preview_id = ?`, id))
	}
	if data(branch.ID) == 0 || len(onDocker(t, r, dr, []string{branch.ID})) < 2 {
		t.Fatalf("the test sees too little: %d databases, %v", data(branch.ID), onDocker(t, r, dr, []string{branch.ID}))
	}
	other := f.previewOf(t, f.a, "other")
	rest := []string{f.depA.ServiceID, other.ID}
	was := slices.DeleteFunc(onDocker(t, r, dr, rest), func(n string) bool { return strings.Contains(n, branch.ID) })
	b := stuckBuilder{f.d.Builder, make(chan string, 2), make(chan bool, 2)}
	f.d.Builder = b
	if w := f.req(t, "POST", "/api/projects/alpha/uploads", f.tokA, tarball(t, "index.js")); w.Code != 202 {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	<-b.started
	pvs, err := f.st.ListPreviews(f.a.ID)
	if err != nil {
		t.Fatal(err)
	}
	upload := pvs[slices.IndexFunc(pvs, func(pv store.Preview) bool { return deploy.IsUploadBranch(pv.Branch) })]
	var told []string
	f.s.PreviewClosed = func(_ context.Context, p store.Project, pv store.Preview) { told = append(told, p.Name+" "+pv.Label) }

	for range 2 { // again is no error: it goes over what is left
		for _, pv := range []store.Preview{upload, branch} { // the upload first: Wait waits for its build
			member.want(t, 202, "DELETE", "/api/projects/alpha/previews/"+pv.ID, "")
			f.s.Wait()
			if got := f.pv(t, pv.ID); got.State != "closed" || data(pv.ID) != 0 {
				t.Errorf("%s: %s, %d databases", pv.Label, got.State, data(pv.ID))
			}
			if got := onDocker(t, r, dr, []string{pv.ID}); len(got) != 0 {
				t.Errorf("%s left in Docker: %v", pv.Label, got)
			}
		}
	}
	if left := f.uploadsLeft(t); len(left) != 0 || len(f.s.uploads) != 0 {
		t.Errorf("the upload is left: %v, %d places", left, len(f.s.uploads))
	}
	if now := onDocker(t, r, dr, rest); !slices.Equal(now, was) || f.pv(t, other.ID).State != "active" {
		t.Errorf("something else changed: %v, was %v", now, was)
	}
	if len(told) != 4 || told[1] != "alpha "+branch.Label {
		t.Errorf("GitHub was told %v", told)
	}
	if w := f.req(t, "GET", "/api/audit", f.tokA, ""); !strings.Contains(w.Body.String(), "alpha preview="+upload.Label+" reason=closed by hand") {
		t.Errorf("audit: %s", w.Body)
	}
	f.d.Builder = b.Builder
	if again := f.previewOf(t, f.a, "feature"); again.ID != branch.ID || again.State != "active" {
		t.Errorf("a push: %+v", again)
	}
}

// An upload that is still being sent to a preview when it is closed ends at
// once, though its client only waits, and does not make the preview again.
// Uploads to production, and of others, go on.
func TestClosePreviewWhileSending(t *testing.T) {
	f := setup(t)
	other, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{uploadAction}})
	if err != nil {
		t.Fatal(err)
	}
	body := tarball(t, "index.js")
	if w := f.req(t, "POST", "/api/projects/alpha/uploads", f.tokA, body); w.Code != 202 {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	pvs, err := f.st.ListPreviews(f.a.ID)
	if err != nil || len(pvs) != 1 {
		t.Fatalf("%v %v", pvs, err)
	}
	srv := httptest.NewServer(f.s)
	defer srv.Close()
	type answer struct {
		code int
		body string
	}
	send := func(token, query string) (rest func(), got chan answer) {
		r, w := io.Pipe()
		req, err := http.NewRequest("POST", srv.URL+"/api/projects/alpha/uploads"+query, r)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		got = make(chan answer, 1)
		go func() {
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				got <- answer{body: err.Error()}
				return
			}
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			got <- answer{resp.StatusCode, string(b)}
		}()
		if _, err := io.WriteString(w, body[:40]); err != nil { // taken: it is being read
			t.Fatal(err)
		}
		return func() { _, _ = io.WriteString(w, body[40:]); _ = w.Close() }, got
	}
	for name, by := range map[string]struct{ token, query string }{ // a team has two places
		"of another":    {other, ""},
		"to production": {f.tokA, "?environment=production"},
	} {
		_, mine := send(f.tokA, "")
		rest, theirs := send(by.token, by.query)
		for end := time.Now().Add(10 * time.Second); len(f.uploadsLeft(t)) < 2; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the uploads never began")
			}
		}
		if w := f.req(t, "DELETE", "/api/projects/alpha/previews/"+pvs[0].ID, f.tokA, ""); w.Code != 202 {
			t.Fatalf("close: %d %s", w.Code, w.Body)
		}
		select {
		case a := <-mine:
			if a.code != 409 || !strings.Contains(a.body, "closed while this was being sent") {
				t.Errorf("the upload: %d %s", a.code, a.body)
			}
		case <-time.After(uploadWindow / 2):
			t.Fatal("still being sent")
		}
		rest()
		if a := <-theirs; a.code != 202 {
			t.Errorf("%s: %d %s", name, a.code, a.body)
		}
		f.s.Wait()
		if got := f.pv(t, pvs[0].ID); got.State != "closed" {
			t.Errorf("it is %s again", got.State)
		}
	}

	// All of it is in, and the preview is closed just before it becomes deploys.
	f.sql(t, `UPDATE previews SET state = 'active'`)
	last := &hookReader{r: strings.NewReader(""), hook: func() {
		if w := f.req(t, "DELETE", "/api/projects/alpha/previews/"+pvs[0].ID, f.tokA, ""); w.Code != 202 {
			t.Errorf("close: %d %s", w.Code, w.Body)
		}
	}}
	if code := f.reqBody(t, "POST", "/api/projects/alpha/uploads", f.tokA, io.MultiReader(strings.NewReader(body), last)); code != 409 {
		t.Errorf("closed at the last byte: %d", code)
	}
	f.s.Wait()
	if got := f.pv(t, pvs[0].ID); got.State != "closed" || len(f.uploadsLeft(t)) != 0 || len(f.s.uploads) != 0 || len(f.s.sending) != 0 {
		t.Errorf("%s, left %v, %d places, %d being sent", got.State, f.uploadsLeft(t), len(f.s.uploads), len(f.s.sending))
	}
	if w := f.req(t, "POST", "/api/projects/alpha/uploads", f.tokA, body); w.Code != 202 {
		t.Errorf("the next upload: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	if got := f.pv(t, pvs[0].ID); got.State != "active" {
		t.Errorf("after the next upload it is %s", got.State)
	}
}

// Only who may deploy previews of that very project closes one, and only while
// that is still so when it is written.
func TestClosePreviewRights(t *testing.T) {
	f := setup(t)
	pv, theirs := f.previewOf(t, f.a, "feat"), f.previewOf(t, f.a2, "feat")
	reader, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: []string{"previews:read", "previews:approve", "deploys:create"}})
	if err != nil {
		t.Fatal(err)
	}
	f.user(t, "b@example.test", f.teamB, store.RoleOwner).want(t, 404, "DELETE", "/api/projects/alpha/previews/"+pv.ID, "")
	for name, c := range map[string]struct {
		tok, path string
		code      int
	}{
		"another team":                 {f.tokB, "alpha/previews/" + pv.ID, 404},
		"a token of another project":   {f.tokScop, "alpha2/previews/" + theirs.ID, 404},
		"through another project":      {f.tokScop, "alpha/previews/" + theirs.ID, 404},
		"through the team's other one": {f.tokA, "alpha2/previews/" + pv.ID, 404},
		"no such":                      {f.tokA, "alpha/previews/pv_1", 404},
		"without the right":            {reader, "alpha/previews/" + pv.ID, 403},
		"nobody":                       {"", "alpha/previews/" + pv.ID, 401},
	} {
		if w := f.req(t, "DELETE", "/api/projects/"+c.path, c.tok, ""); w.Code != c.code {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	// The membership ends between the check and the write.
	late := f.user(t, "late@example.test", store.DefaultTeam, store.RoleMember)
	f.sql(t, `CREATE TRIGGER late AFTER INSERT ON audit WHEN NEW.action = 'previews:teardown' BEGIN DELETE FROM memberships WHERE user_id = 'u_late@example.test'; END`)
	if w := late.do(t, "DELETE", "/api/projects/alpha/previews/"+pv.ID, ""); w.Code < 400 || w.Code >= 500 {
		t.Errorf("access lost: %d %s", w.Code, w.Body)
	}
	f.sql(t, `DROP TRIGGER late`)
	// So does the project.
	f.sql(t, `CREATE TRIGGER late AFTER INSERT ON audit WHEN NEW.action = 'previews:teardown' BEGIN UPDATE projects SET deleting = 1 WHERE name = 'alpha'; END`)
	for range 2 { // as it begins, and once it has begun
		if w := f.req(t, "DELETE", "/api/projects/alpha/previews/"+pv.ID, f.tokA, ""); w.Code != 409 {
			t.Errorf("of a project being deleted: %d %s", w.Code, w.Body)
		}
	}
	f.s.Wait()
	for _, x := range []store.Preview{pv, theirs} {
		if got := f.pv(t, x.ID); got.State != "active" {
			t.Errorf("%s is %s", x.Label, got.State)
		}
	}
}

// The box owner closes a preview of another team only while it holds up a low
// disk, learns no more than its name, and both teams can read who did it.
func TestCloseBoxPreview(t *testing.T) {
	f := setup(t)
	bravo, err := f.st.CreateProject(store.Project{TeamID: f.teamB, Name: "bravo", RepoURL: "https://140.82.112.3/x/b.git"})
	if err != nil {
		t.Fatal(err)
	}
	hog, small := f.previewOf(t, bravo, "hog"), f.previewOf(t, bravo, "small")
	boss := f.setupOwner(t)
	disk := deploy.DiskStatus{Low: true, Detail: "make room", Previews: []deploy.DiskPreview{{Project: "bravo", Preview: hog.Label, Bytes: 5 << 30}}}
	meanwhile := func() {}
	f.s.Disk = func() (deploy.DiskStatus, bool) { meanwhile(); return disk, true }
	path := "/api/box/previews/"

	const seen = `"diskPreviews":[{"project":"bravo","preview":"bravo-git-hog","bytes":5368709120}]`
	if w := boss.want(t, 200, "GET", "/api/network", ""); !strings.Contains(w.Body.String(), seen) {
		t.Errorf("box owner: %s", w.Body)
	}
	member, bOwner := f.user(t, "m@example.test", store.DefaultTeam, store.RoleMember), f.user(t, "b@example.test", f.teamB, store.RoleOwner)
	for _, b := range []*browser{member, bOwner} {
		if w := b.want(t, 200, "GET", "/api/network", ""); strings.Contains(w.Body.String(), "diskPreviews") {
			t.Errorf("somebody else: %s", w.Body)
		}
	}
	member.want(t, 403, "DELETE", path+hog.Label, "")
	bOwner.want(t, 404, "DELETE", path+hog.Label, "")
	for _, tok := range []string{f.tokB, f.tokScop} {
		if w := f.req(t, "DELETE", path+hog.Label, tok, ""); w.Code != 404 {
			t.Errorf("another token: %d", w.Code)
		}
	}
	if w := boss.want(t, 403, "DELETE", path+hog.Label, ""); !strings.Contains(w.Body.String(), `"reauth"`) {
		t.Errorf("not confirmed: %s", w.Body)
	}
	boss.reauth(t)
	for _, name := range []string{small.Label, hog.ID, "bravo", "nothing"} { // not what it was told of
		boss.want(t, 404, "DELETE", path+name, "")
	}
	disk.Low = false
	boss.want(t, 404, "DELETE", path+hog.Label, "")
	disk.Low = true
	// No owner any more by the time it is written.
	late := f.user(t, "late@example.test", store.DefaultTeam, store.RoleOwner)
	late.reauth(t)
	meanwhile = func() { f.sql(t, `UPDATE memberships SET role = 'member' WHERE user_id = 'u_late@example.test'`) }
	if w := late.do(t, "DELETE", path+hog.Label, ""); w.Code < 400 || w.Code >= 500 {
		t.Errorf("access lost: %d %s", w.Code, w.Body)
	}
	meanwhile = func() {}
	f.s.Wait()
	if f.pv(t, hog.ID).State != "active" {
		t.Fatal("closed by somebody who may not")
	}
	if err := f.st.ClosePreviewForBox(store.Actor{TokenID: "t_none"}, bravo.ID, hog.ID); !errors.Is(err, store.ErrActor) {
		t.Errorf("a token that is gone: %v", err)
	}

	if w := f.req(t, "DELETE", path+hog.Label, f.tokA, ""); w.Code != 202 {
		t.Fatalf("close: %d %s", w.Code, w.Body)
	}
	f.s.Wait()
	if f.pv(t, hog.ID).State != "closed" || f.pv(t, small.ID).State != "active" {
		t.Error("not that one alone")
	}
	for team, by := range map[string]string{store.DefaultTeam: f.tokAID, f.teamB: "box owner"} {
		es, err := f.st.ListAudit(team, 1)
		if err != nil || len(es) != 1 || es[0].Actor != by || es[0].Target != "bravo preview="+hog.Label+" reason=closed by the box owner" {
			t.Errorf("audit of %s = %+v, %v", team, es, err)
		}
	}
}
