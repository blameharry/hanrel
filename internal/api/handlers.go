package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/egress"
	"github.com/blameharry/hanrel/internal/secrets"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

const (
	maxTTLDays     = 365
	defaultTTLDays = 90
)

func (s *Server) audit(r *http.Request, tok store.Token, action, target string) error {
	return s.st.Audit(store.AuditEntry{TeamID: tok.TeamID, Actor: tok.ID, Action: action, Target: target, IP: remoteIP(r)})
}

// changes names the settings a patch sets, for the audit log. The patch was read
// into a config before, so these are only names hanrel knows; no values, since a
// command can hold a secret.
func changes(patch json.RawMessage) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(patch, &fields) != nil || len(fields) == 0 {
		return ""
	}
	return " changes=" + strings.Join(slices.Sorted(maps.Keys(fields)), ",")
}

// project resolves the {name} path value inside tok's team and project scope.
// It writes a 404 (or 500) and returns false otherwise.
func (s *Server) project(w http.ResponseWriter, r *http.Request, tok store.Token) (store.Project, bool) {
	p, ok := s.projectByRef(w, tok, r.PathValue("name"))
	return p, ok && unchanging(w, r, p)
}

// unchanging refuses a request that would change a project being deleted.
func unchanging(w http.ResponseWriter, r *http.Request, p store.Project) bool {
	if !p.Deleting || safeMethod(r.Method) {
		return true
	}
	writeErr(w, http.StatusConflict, store.ErrProjectDeleting.Error())
	return false
}

func (s *Server) projectByRef(w http.ResponseWriter, tok store.Token, idOrName string) (store.Project, bool) {
	p, err := s.st.GetProject(tok.TeamID, idOrName)
	if errors.Is(err, store.ErrNotFound) || (err == nil && tok.ProjectID != "" && p.ID != tok.ProjectID) {
		writeErr(w, http.StatusNotFound, "project not found")
		return store.Project{}, false
	}
	if err != nil {
		internal(w, "get project", err)
		return store.Project{}, false
	}
	return p, true
}

// deploy resolves the {id} path value, then checks its project is in tok's
// team and scope. store.ProjectByID is not team scoped, so the check is here.
func (s *Server) deploy(w http.ResponseWriter, r *http.Request, tok store.Token) (store.Deploy, store.Project, bool) {
	dep, err := s.st.GetDeploy(r.PathValue("id"))
	var p store.Project
	if err == nil {
		p, err = s.st.ProjectByID(dep.ProjectID)
	}
	if errors.Is(err, store.ErrNotFound) || (err == nil && (p.TeamID != tok.TeamID || (tok.ProjectID != "" && p.ID != tok.ProjectID))) {
		writeErr(w, http.StatusNotFound, "deploy not found")
		return store.Deploy{}, store.Project{}, false
	}
	if err != nil {
		internal(w, "get deploy", err)
		return store.Deploy{}, store.Project{}, false
	}
	return dep, p, unchanging(w, r, p)
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request, tok store.Token) {
	if tok.ProjectID != "" {
		writeErr(w, http.StatusForbidden, "a project scoped token cannot create projects")
		return
	}
	var in struct {
		Name    string `json:"name"`
		RepoURL string `json:"repoUrl"`
		Branch  string `json:"branch"`
		Port    int    `json:"port"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	if in.Branch == "" {
		in.Branch = "main"
	}
	if in.Port == 0 {
		in.Port = 3000
	}
	bad := func(field, msg string) { writeErr(w, http.StatusBadRequest, field+": "+msg) }
	if err := validate.ProjectName(in.Name); err != nil {
		bad("name", err.Error())
		return
	}
	if !s.allowLocal || !filepath.IsAbs(in.RepoURL) {
		// https only: ssh would offer the host's keys to any server a tenant names.
		// Private GitHub repos are fetched over https once linked (installation tokens).
		if !strings.HasPrefix(in.RepoURL, "https://") {
			bad("repoUrl", "ssh is not supported, only https repository URLs; to deploy a private GitHub repo, link the GitHub repo to the project")
			return
		}
		if err := validate.GitURL(r.Context(), in.RepoURL, s.resolve); err != nil {
			bad("repoUrl", err.Error())
			return
		}
	}
	if err := validate.Ref(in.Branch); err != nil {
		bad("branch", err.Error())
		return
	}
	if in.Port < 1 || in.Port > 65535 {
		bad("port", "must be 1 to 65535")
		return
	}
	if err := s.audit(r, tok, "projects:create", in.Name); err != nil {
		internal(w, "audit", err)
		return
	}
	p, err := s.st.CreateProject(store.Project{TeamID: tok.TeamID, Name: in.Name, RepoURL: in.RepoURL, Branch: in.Branch, Port: in.Port})
	if errors.Is(err, store.ErrHostTaken) || (err != nil && strings.Contains(err.Error(), "UNIQUE")) {
		writeErr(w, http.StatusConflict, "name: already taken")
		return
	}
	if err != nil {
		internal(w, "create project", err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (s *Server) listProjects(w http.ResponseWriter, _ *http.Request, tok store.Token) {
	ps, err := s.st.ListProjects(tok.TeamID)
	if err != nil {
		internal(w, "list projects", err)
		return
	}
	out := []store.Project{}
	for _, p := range ps {
		if tok.ProjectID == "" || p.ID == tok.ProjectID {
			out = append(out, p)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// updateProject sets the private egress opt-in and the fork preview env
// opt-in. A private egress change is applied to running containers (an
// egress sync) before answering, so an opt-out never waits for the next
// deploy. A failed sync answers 500: the setting is saved and applies at the
// next successful sync.
func (s *Server) updateProject(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	var in store.ProjectChange
	if !decode(w, r, &in, false) {
		return
	}
	if in.PrivateEgress == nil && in.ForkPreviewEnv == nil && in.Branch == nil {
		writeErr(w, http.StatusBadRequest, "privateEgress, forkPreviewEnv or branch: required")
		return
	}
	role := store.RoleMember
	if in.Branch != nil {
		if !s.checkBranch(w, r, tok, p, *in.Branch) {
			return
		}
		role = store.RoleOwner
	}
	// Turning private egress on needs the host egress floor, which keeps the
	// host's own private addresses out of reach. Tested before anything is
	// saved, so it is never on without the floor for a moment, and a project
	// that has it already keeps it.
	if in.PrivateEgress != nil && *in.PrivateEgress && !p.PrivateEgress && s.d.Egress != nil {
		if err := s.d.Egress(context.WithoutCancel(r.Context())); errors.Is(err, egress.ErrFloor) {
			writeErr(w, http.StatusServiceUnavailable, "privateEgress was not turned on. "+deploy.ErrPaused.Error())
			return
		}
	}
	target := p.Name
	if in.PrivateEgress != nil {
		target += fmt.Sprintf(" privateEgress=%t", *in.PrivateEgress)
	}
	if in.ForkPreviewEnv != nil {
		target += fmt.Sprintf(" forkPreviewEnv=%t", *in.ForkPreviewEnv)
	}
	if in.PrivateEgress != nil || in.ForkPreviewEnv != nil {
		if err := s.audit(r, tok, "projects:update", target); err != nil {
			internal(w, "audit", err)
			return
		}
	}
	if in.Branch != nil {
		if err := s.audit(r, tok, "projects:branch", p.Name+" "+p.Branch+" -> "+*in.Branch); err != nil {
			internal(w, "audit", err)
			return
		}
	}
	p, err := s.st.ChangeProject(actor(r, tok, role), p.ID, in)
	if err != nil {
		writeFailed(w, "update project", err)
		return
	}
	if in.Branch != nil {
		s.closeBranchPreview(p)
	}
	if in.PrivateEgress == nil {
		writeJSON(w, http.StatusOK, p)
		return
	}
	if s.d.Egress != nil {
		err := s.d.Egress(context.WithoutCancel(r.Context())) // a client that goes away must not cut a sync short
		// Without the floor the sync itself is still done: an opt-out counts.
		if err != nil && !errors.Is(err, egress.ErrFloor) {
			slog.Error("api", "op", "egress sync", "project", p.Name, "privateEgress", p.PrivateEgress, "err", err)
			writeErr(w, http.StatusInternalServerError, "privateEgress saved but not yet applied: the egress sync failed (see the hanrel serve log); it applies at the next successful sync (deploy, rollback or serve restart)")
			return
		}
	}
	writeJSON(w, http.StatusOK, p)
}

// background runs a prepared deploy under the server lifetime context, so a
// client disconnect never cancels a build or a swap, but Shutdown does. It
// returns false, starting nothing, once Shutdown has begun.
func (s *Server) background(dep store.Deploy) bool {
	return s.spawn(func() {
		if _, err := s.d.Execute(s.ctx, dep); err != nil { // errors from Execute are redacted
			slog.Warn("deploy failed", "deploy", dep.ID, "err", err)
		}
	})
}

// spawn runs f (which must end when s.ctx does) so that Shutdown waits for
// it, or returns false once Shutdown has begun.
func (s *Server) spawn(f func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.wg.Go(f)
	return true
}

// start audits a prepared deploy and runs it. A failed audit write fails the
// deploy before it runs (fail closed), and so does a server shutting down.
func (s *Server) start(w http.ResponseWriter, r *http.Request, tok store.Token, action, target string, dep store.Deploy) {
	fail := func(why string) error {
		dep.Status, dep.Error = "failed", why
		return s.st.UpdateDeploy(dep)
	}
	if err := s.audit(r, tok, action, target); err != nil {
		internal(w, "audit", errors.Join(err, fail("audit write failed")))
		return
	}
	if !s.background(dep) {
		if err := fail("server shutting down"); err != nil {
			slog.Warn("record deploy refused at shutdown", "deploy", dep.ID, "err", err)
		}
		writeErr(w, http.StatusServiceUnavailable, "server shutting down")
		return
	}
	writeJSON(w, http.StatusAccepted, dep)
}

func (s *Server) createDeploy(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, svc, ok := s.service(w, r, tok)
	if !ok {
		return
	}
	var in struct {
		Ref string `json:"ref"`
	}
	if !decode(w, r, &in, true) {
		return
	}
	if in.Ref == "" {
		in.Ref = p.Branch
	}
	if err := validate.Ref(in.Ref); err != nil {
		writeErr(w, http.StatusBadRequest, "ref: "+err.Error())
		return
	}
	if err := s.d.CheckDomains(r.Context(), p); err != nil {
		internal(w, "prepare deploy", err)
		return
	}
	dep, err := s.d.PrepareService(svc, in.Ref)
	if err != nil {
		internal(w, "prepare deploy", err)
		return
	}
	s.start(w, r, tok, "deploys:create", auditName(p, svc)+"/"+dep.ID, dep)
}

// listDeploys lists the newest deploys, previews included, of the project or
// of the one service the route names, which may be one only previews have.
func (s *Server) listDeploys(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	ref := r.PathValue("service")
	if ref != "" && !s.serviceAnywhere(w, p, ref) {
		return
	}
	ds, err := s.st.ListDeploys(p.ID, ref, 50)
	if err != nil {
		internal(w, "list deploys", err)
		return
	}
	svcs, err := s.st.ListServices(p.ID)
	if err != nil {
		internal(w, "list services", err)
		return
	}
	byID := map[string]*store.Service{}
	for i := range svcs {
		byID[svcs[i].ID] = &svcs[i]
	}
	out := []deployView{}
	for _, d := range ds {
		if byID[d.ServiceID] == nil && d.PreviewID != "" { // one only its branch declares, or deleted
			svc, err := s.st.DeployService(d)
			if err == nil {
				byID[d.ServiceID] = &svc
			} else if !errors.Is(err, store.ErrNotFound) {
				internal(w, "deploy service", err)
				return
			}
		}
		out = append(out, s.viewDeploy(p, byID[d.ServiceID], d))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getDeploy(w http.ResponseWriter, r *http.Request, tok store.Token) {
	dep, p, ok := s.deploy(w, r, tok)
	if !ok {
		return
	}
	view := s.viewDeploy(p, nil, dep)
	svc, err := s.st.DeployService(dep)
	if err == nil {
		view = s.viewDeploy(p, &svc, dep)
	} else if !errors.Is(err, store.ErrNotFound) {
		internal(w, "get service", err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// listFunctions lists the api/ functions in a deploy's image.
func (s *Server) listFunctions(w http.ResponseWriter, r *http.Request, tok store.Token) {
	dep, _, ok := s.deploy(w, r, tok)
	if !ok {
		return
	}
	fs, total, err := s.d.Functions(r.Context(), dep)
	if err != nil {
		internal(w, "list functions", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"functions": fs, "total": total})
}

func (s *Server) rollback(w http.ResponseWriter, r *http.Request, tok store.Token) {
	target, p, ok := s.deploy(w, r, tok)
	if !ok {
		return
	}
	dep, err := s.d.PrepareRollback(r.Context(), target.ID)
	if errors.Is(err, deploy.ErrImagePruned) {
		writeErr(w, http.StatusConflict, "the image of this deploy is not on this server any more (only the newest 10 are kept); deploy its commit again")
		return
	}
	if errors.Is(err, deploy.ErrServiceDeleted) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		internal(w, "prepare rollback", err)
		return
	}
	s.start(w, r, tok, "deploys:rollback", p.Name+"/"+dep.ID+" from "+target.ID, dep)
}

// environmentOf reads ?environment=, production (the default) or preview;
// previews read only preview, production reads only production.
func environmentOf(w http.ResponseWriter, r *http.Request) (string, bool) {
	switch e := r.URL.Query().Get("environment"); e {
	case "":
		return store.EnvProduction, true
	case store.EnvProduction, store.EnvPreview:
		return e, true
	}
	writeErr(w, http.StatusBadRequest, "environment: must be production or preview")
	return "", false
}

func managedEnv(w http.ResponseWriter) {
	writeErr(w, http.StatusConflict, "key: hanrel.yaml sets this value; change it there, or mark it sync: false")
}

func (s *Server) setEnv(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, svc, ok := s.service(w, r, tok)
	if !ok {
		return
	}
	key := r.PathValue("key")
	if err := validate.EnvKey(key); err != nil {
		writeErr(w, http.StatusBadRequest, "key: "+err.Error())
		return
	}
	environment, ok := environmentOf(w, r)
	if !ok {
		return
	}
	var in struct {
		Value *string `json:"value"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	if in.Value == nil {
		writeErr(w, http.StatusBadRequest, "value: required")
		return
	}
	sealed, err := secrets.Seal(s.d.Key, []byte(*in.Value))
	if err != nil {
		internal(w, "seal", err)
		return
	}
	// The audit entry names the key only, never the value.
	if err := s.audit(r, tok, "env:write", auditName(p, svc)+"/"+key+" environment="+environment); err != nil {
		internal(w, "audit", err)
		return
	}
	err = s.st.SetEnv(svc.ID, environment, key, sealed)
	if errors.Is(err, store.ErrManaged) {
		managedEnv(w)
		return
	}
	if err != nil {
		internal(w, "set env", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// sse writes each line it receives as one server-sent event and flushes.
type sse struct {
	w  io.Writer
	rc *http.ResponseController
}

func (e sse) Write(p []byte) (int, error) {
	s := strings.TrimSuffix(string(p), "\n")
	for line := range strings.SplitSeq(s, "\n") {
		if _, err := fmt.Fprintf(e.w, "data: %s\n\n", strings.ReplaceAll(line, "\r", "")); err != nil {
			return 0, err
		}
	}
	_ = e.rc.Flush() // a writer that cannot flush still gets the data at the end
	return len(p), nil
}

func (s *Server) streamLogs(w http.ResponseWriter, r *http.Request, tok store.Token) {
	dep, _, ok := s.deploy(w, r, tok)
	if !ok {
		return
	}
	kind := r.URL.Query().Get("type")
	if kind == "" {
		kind = "runtime"
	}
	follow := r.URL.Query().Get("follow") == "1"
	var src func(io.Writer) error
	ctx, stop := s.whileAuthorized(r, tok, "logs:read")
	defer stop()
	switch kind {
	case "runtime":
		if keepsOutput(dep) {
			f, err := os.Open(deploy.RuntimeLogPath(s.d.DataDir, dep.ID))
			if err == nil {
				defer func() { _ = f.Close() }() // read only
				src = func(out io.Writer) error { _, err := io.Copy(out, f); return err }
				break
			}
			if !errors.Is(err, os.ErrNotExist) {
				internal(w, "open runtime log", err)
				return
			}
		}
		if dep.ContainerID == "" || dep.Status == "failed" {
			writeErr(w, http.StatusNotFound, "this deploy never ran, or it was replaced: its app's output is gone")
			return
		}
		// The app's own output does not say why it ended: last, where a reader
		// ends up, or first when there is no last line.
		src = func(out io.Writer) error {
			if follow {
				sayRestarts(out, dep)
				s.sayUnwell(out, dep)
				return s.logs.Logs(ctx, dep.ContainerID, follow, out)
			}
			end := &lineEnd{w: out}
			err := s.logs.Logs(ctx, dep.ContainerID, follow, end)
			if end.open {
				_, _ = io.WriteString(out, "\n") // the client may be gone
			}
			sayRestarts(out, dep)
			s.sayUnwell(out, dep)
			return err
		}
	case "build":
		f, err := os.Open(deploy.BuildLogPath(s.d.DataDir, dep.ID))
		if errors.Is(err, os.ErrNotExist) {
			writeErr(w, http.StatusNotFound, "no build log")
			return
		}
		if err != nil {
			internal(w, "open build log", err)
			return
		}
		defer func() { _ = f.Close() }() // read only
		src = func(out io.Writer) error {
			return tail(ctx, f, follow, out, func() (bool, error) {
				x, err := s.st.GetDeploy(dep.ID)
				return x.Status != "building", err
			})
		}
	default:
		writeErr(w, http.StatusBadRequest, "type: must be build or runtime")
		return
	}
	vals, err := s.d.SecretValues(dep)
	if err != nil {
		internal(w, "secret values", err)
		return
	}
	stream(ctx, w, src, vals, dep.ID)
}

// sayRestarts adds hanrel's line about the restarts of dep to its runtime log.
func sayRestarts(out io.Writer, dep store.Deploy) {
	if r := dep.Restarts; r != nil {
		times := "once"
		if r.Count > 1 {
			times = fmt.Sprintf("%d times", r.Count)
		}
		if r.OutOfMemory > 0 {
			times += fmt.Sprintf(" (%d for memory)", r.OutOfMemory)
		}
		if r.Killed > 0 {
			times += fmt.Sprintf(" (%d killed, probably for memory)", r.Killed)
		}
		_, _ = fmt.Fprintf(out, "hanrel: restarted %s since it went live, last at %s: %s\n", times, r.At.UTC().Format(time.RFC3339), r.Reason) // the client may be gone
	}
}

// sayUnwell adds why live dep did not pass its last health check, if so.
func (s *Server) sayUnwell(out io.Writer, dep store.Deploy) {
	if u := s.d.Unwell(dep.ID); u != nil && dep.Status == "live" {
		_, _ = fmt.Fprintf(out, "hanrel: not healthy when last asked at %s: %s\n", u.At.UTC().Format(time.RFC3339), u.Reason) // the client may be gone
	}
}

// lineEnd notes whether what is written through it ends in the middle of a line.
type lineEnd struct {
	w    io.Writer
	open bool
}

func (l *lineEnd) Write(p []byte) (int, error) {
	if len(p) > 0 {
		l.open = p[len(p)-1] != '\n'
	}
	return l.w.Write(p)
}

// stream sends src's lines, redacted, as server-sent events. id names it in
// hanrel's own log. An error once ctx has ended is the caller leaving.
func stream(ctx context.Context, w http.ResponseWriter, src func(io.Writer) error, vals [][]byte, id string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	red := secrets.Redactor(sse{w: w, rc: http.NewResponseController(w)}, vals)
	err := errors.Join(src(red), red.Close())
	if err != nil && ctx.Err() == nil {
		slog.Warn("log stream", "id", id, "err", err)
		_, _ = io.WriteString(w, "event: error\ndata: log stream ended with an error\n\n") // client may be gone
	}
}

// tail copies a log file; with follow it keeps reading until ended reports
// that nothing more will be written.
func tail(ctx context.Context, f *os.File, follow bool, out io.Writer, ended func() (bool, error)) error {
	for {
		if _, err := io.Copy(out, f); err != nil {
			return err
		}
		if !follow {
			return nil
		}
		done, err := ended()
		if err != nil {
			return err
		}
		if done {
			_, err := io.Copy(out, f) // the tail written just before the end was recorded
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request, tok store.Token) {
	var in struct {
		ProjectID string   `json:"projectId"`
		Actions   []string `json:"actions"`
		TTLDays   int      `json:"ttlDays"`
		Name      string   `json:"name"`
	}
	if x, ok := sessionOf(r); ok && !freshSession(w, x) {
		return
	}
	if !decode(w, r, &in, false) {
		return
	}
	if in.Name = strings.TrimSpace(in.Name); in.Name != "" && !validName(in.Name) {
		writeErr(w, http.StatusBadRequest, "name: at most 100 characters")
		return
	}
	if len(in.Actions) == 0 {
		writeErr(w, http.StatusBadRequest, "actions: at least one is required")
		return
	}
	for _, a := range in.Actions {
		if !slices.Contains(allActions, a) {
			writeErr(w, http.StatusBadRequest, "actions: unknown action "+a)
			return
		}
	}
	for _, a := range in.Actions {
		if !slices.Contains(tok.Actions, a) {
			writeErr(w, http.StatusForbidden, "actions: cannot grant "+a+", which this token lacks")
			return
		}
	}
	if in.TTLDays == 0 {
		in.TTLDays = defaultTTLDays
	}
	if in.TTLDays < 1 || in.TTLDays > maxTTLDays {
		writeErr(w, http.StatusBadRequest, "ttlDays: must be 1 to 365")
		return
	}
	// A project scoped token can only mint tokens for its own project.
	if in.ProjectID == "" {
		in.ProjectID = tok.ProjectID
	}
	projectID := ""
	if in.ProjectID != "" {
		p, ok := s.projectByRef(w, tok, in.ProjectID)
		if !ok {
			return
		}
		projectID = p.ID
	}
	// A minted token never outlives its parent, so a leaked short lived token
	// cannot renew itself forever.
	exp := time.Now().Add(time.Duration(in.TTLDays) * 24 * time.Hour)
	if tok.ExpiresAt.Before(exp) {
		exp = tok.ExpiresAt
	}
	plain, saved, err := s.st.CreateTokenAs(actor(r, tok, store.RoleMember), store.Token{
		Name: in.Name, UserID: tok.UserID, TeamID: tok.TeamID, ProjectID: projectID, Actions: slices.Compact(slices.Sorted(slices.Values(in.Actions))),
		ExpiresAt: exp,
	})
	if errors.Is(err, store.ErrActor) {
		accessChanged(w)
		return
	}
	if err != nil {
		internal(w, "create token", err)
		return
	}
	if err := s.audit(r, tok, "tokens:create", saved.ID); err != nil {
		// Fail closed: an unaudited token must not stay usable.
		err = errors.Join(err, s.st.RevokeToken(tok.TeamID, "", saved.ID))
		internal(w, "audit", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"token": plain, "id": saved.ID, "expiresAt": saved.ExpiresAt})
}

func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request, tok store.Token) {
	id := r.PathValue("id")
	var err error
	if tok.Role == store.RoleMember { // only their own; anyone else's is not found
		err = s.st.RevokeUserToken(tok.TeamID, tok.ProjectID, tok.UserID, id)
	} else {
		err = s.st.RevokeToken(tok.TeamID, tok.ProjectID, id)
	}
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "token not found")
		return
	}
	if err != nil {
		internal(w, "revoke token", err)
		return
	}
	if err := s.audit(r, tok, "tokens:revoke", id); err != nil {
		internal(w, "audit", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listAudit(w http.ResponseWriter, r *http.Request, tok store.Token) {
	if tok.ProjectID != "" {
		writeErr(w, http.StatusForbidden, "the audit log is team wide; a project scoped token cannot read it")
		return
	}
	var before int64
	if q := r.URL.Query().Get("before"); q != "" {
		var err error
		if before, err = strconv.ParseInt(q, 10, 64); err != nil || before < 1 {
			writeErr(w, http.StatusBadRequest, "before: must be an entry id")
			return
		}
	}
	es, err := s.st.ListAuditBefore(tok.TeamID, before, 100)
	if err != nil {
		internal(w, "list audit", err)
		return
	}
	if es == nil {
		es = []store.AuditEntry{}
	}
	writeJSON(w, http.StatusOK, es)
}
