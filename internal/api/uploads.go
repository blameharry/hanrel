package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/blameharry/hanrel/internal/build"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

const (
	uploadRoute = "POST /api/projects/{name}/uploads"
	// uploadAction is an action of its own, not deploys:create: a token that can
	// only deploy what is in the repo cannot read a service's env values, and one
	// that can upload runs any code with them.
	uploadAction = "deploys:upload"
	// maxUploads is how many uploads the box holds at a time, from the first
	// byte to the end of the last build, so at most this many times the unpacked
	// limit is on disk.
	maxUploads = 4
	// maxTeamUploads of those are one team's at most.
	maxTeamUploads = 2
)

// uploadTimeout bounds sending and unpacking a directory together. A client must
// also send uploadMinimum bytes in every uploadWindow, so that a slow one does
// not hold a place for all of that time.
var (
	uploadTimeout       = 15 * time.Minute
	uploadWindow        = 30 * time.Second
	uploadMinimum int64 = 256 << 10
)

// refusedGrace is how long a refused client may still send, so that it reads
// the answer rather than a reset connection.
const refusedGrace = 2 * time.Second

// takeUpload takes one of the box's places for team, and says why not.
func (s *Server) takeUpload(team string) (why string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := 0
	for _, n := range s.uploads {
		all += n
	}
	switch {
	case s.uploads[team] >= maxTeamUploads:
		return "your team has two uploads going already, try again when one is built"
	case all >= maxUploads:
		return "the box is busy with other uploads, try again shortly"
	}
	if s.uploads == nil {
		s.uploads = map[string]int{}
	}
	s.uploads[team]++
	return ""
}

func (s *Server) endUpload(team string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.uploads[team]--; s.uploads[team] <= 0 {
		delete(s.uploads, team)
	}
}

// errClosedMeanwhile is why an upload to a preview that was just closed ends.
var errClosedMeanwhile = errors.New("the preview was closed while this was being sent; upload again to make it anew")

func previewKey(projectID, branch string) string { return projectID + " " + branch }

// sendingTo returns a context that ends, with the cause errClosedMeanwhile, when
// the preview key names is closed, and its release.
func (s *Server) sendingTo(ctx context.Context, key string) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sending == nil {
		s.sending = map[string]map[*context.CancelCauseFunc]bool{}
	}
	if s.sending[key] == nil {
		s.sending[key] = map[*context.CancelCauseFunc]bool{}
	}
	s.sending[key][&cancel] = true
	return ctx, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if delete(s.sending[key], &cancel); len(s.sending[key]) == 0 {
			delete(s.sending, key)
		}
		cancel(nil)
	}
}

func closedMeanwhile(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errClosedMeanwhile)
}

// uploadBy is an upload of tok's, without its directory.
func (s *Server) uploadBy(tok store.Token) (deploy.Upload, error) {
	if tok.UserID == "" {
		return deploy.Upload{Who: "token " + tok.ID, WhoID: tok.ID}, nil
	}
	who, err := s.st.UserByID(tok.UserID)
	return deploy.Upload{Who: who.Email, WhoID: who.ID}, err
}

var errSlowUpload = errors.New("the upload was too slow: it has to send 256 KB in 30 seconds, and all of it in 15 minutes")

// pacedReader reads an upload's body, and fails with errSlowUpload when the
// client is too slow. The connection's read deadline ends a read that waits.
type pacedReader struct {
	r   io.Reader
	rc  *http.ResponseController
	end time.Time // of the current window
	got int64     // in it
}

func (p *pacedReader) Read(b []byte) (int, error) {
	if now := time.Now(); p.end.IsZero() || now.After(p.end) {
		if !p.end.IsZero() && p.got < uploadMinimum {
			return 0, errSlowUpload
		}
		p.end, p.got = now.Add(uploadWindow), 0
		_ = p.rc.SetReadDeadline(p.end.Add(time.Second)) // a recorder in a test has none
	}
	n, err := p.r.Read(b)
	p.got += int64(n)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		err = errSlowUpload // the original names a socket of the box
	}
	return n, err
}

func isUpload(r *http.Request) bool {
	return r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/projects/") && strings.HasSuffix(r.URL.Path, "/uploads")
}

// upload authorizes an upload before a byte of its body is read. createUpload
// does so again once all of it is in.
func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength > build.MaxUpload {
		writeErr(w, http.StatusRequestEntityTooLarge, uploadTooLarge)
		return
	}
	// Before it answers, the server reads what is left of a body, for as long as
	// the client likes. A deadline stays on until an upload is in.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(uploadWindow))
	r.Body = http.MaxBytesReader(w, r.Body, build.MaxUpload)
	authed, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	s.mux.mux.ServeHTTP(w, authed)
}

const uploadTooLarge = "upload: over 200 MB compressed; leave out what the build does not need with .gitignore or .dockerignore"

// createUpload deploys an uploaded directory: every service of it to the
// caller's own preview, or one service to production.
func (s *Server) createUpload(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	prod := false
	switch env := r.URL.Query().Get("environment"); env {
	case "", store.EnvPreview:
	case store.EnvProduction:
		prod = true
	default:
		writeErr(w, http.StatusBadRequest, "environment: must be preview or production")
		return
	}
	service := r.URL.Query().Get("service")
	if service != "" && !prod {
		writeErr(w, http.StatusBadRequest, "service: a preview deploys every service; name one only with environment=production")
		return
	}
	if s.d.DiskLow() { // before a byte of it is read
		s.uploadDiskLow(w)
		return
	}
	team := p.TeamID
	if why := s.takeUpload(team); why != "" {
		w.Header().Set("Retry-After", "30")
		writeErr(w, http.StatusTooManyRequests, why)
		return
	}
	dir := ""
	done := sync.OnceFunc(func() {
		if dir != "" {
			if err := os.RemoveAll(dir); err != nil {
				slog.Warn("remove upload", "err", err)
			}
		}
		s.endUpload(team)
	})
	running := false
	defer func() {
		if !running {
			done()
		}
	}()

	rc := http.NewResponseController(w)
	ctx, cancel := context.WithTimeout(r.Context(), uploadTimeout)
	defer cancel()
	ctx, release := s.d.Writes(ctx, !prod) // cancelled if the disk runs low, like a build
	defer release()
	u, err := s.uploadBy(tok)
	if err != nil {
		internal(w, "upload user", err)
		return
	}
	if !prod {
		var sent func()
		ctx, sent = s.sendingTo(ctx, previewKey(p.ID, u.Branch()))
		defer sent()
	}
	// A read that waits for the client does not see that ctx ended.
	stop := context.AfterFunc(ctx, func() { _ = rc.SetReadDeadline(time.Now()) })
	dir, err = build.Unpack(ctx, filepath.Join(s.d.DataDir, "builds"), &pacedReader{r: r.Body, rc: rc})
	stop()
	if err != nil {
		_ = rc.SetReadDeadline(time.Now().Add(refusedGrace)) // see upload
	} else {
		_ = rc.SetReadDeadline(time.Time{}) // it would cut off the connection's next request
	}
	if closedMeanwhile(ctx) {
		_ = rc.SetReadDeadline(time.Now().Add(refusedGrace))
		writeErr(w, http.StatusConflict, errClosedMeanwhile.Error())
		return
	}
	if err != nil && deploy.CutOff(ctx) {
		s.uploadDiskLow(w)
		return
	}
	if _, big := errors.AsType[*http.MaxBytesError](err); big {
		writeErr(w, http.StatusRequestEntityTooLarge, uploadTooLarge)
		return
	}
	if errors.Is(err, errSlowUpload) || errors.Is(err, context.DeadlineExceeded) {
		writeErr(w, http.StatusRequestTimeout, errSlowUpload.Error())
		return
	}
	if r.Context().Err() != nil {
		return // the client left; what it sent is gone
	}
	if errors.Is(err, validate.ErrInvalid) {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		internal(w, "unpack upload", err)
		return
	}

	// The caller may have lost its rights, or the project gone, meanwhile.
	if r, ok = s.authenticate(w, r); !ok {
		return
	}
	tok, _ = r.Context().Value(tokenKey{}).(store.Token)
	if lacks(w, tok, uploadAction) {
		return
	}
	if p, ok = s.project(w, r, tok); !ok {
		return
	}
	u.Dir = dir
	target, environment := p.Name, store.EnvPreview
	var svc store.Service
	if prod {
		r.SetPathValue("service", service)
		if p, svc, ok = s.service(w, r, tok); !ok {
			return
		}
		target, environment = auditName(p, svc), store.EnvProduction
	}
	var deps []store.Deploy
	host := ""
	if prod {
		if err = s.d.CheckDomains(r.Context(), p); err == nil {
			var dep store.Deploy
			dep, err = s.d.PrepareUpload(svc, u)
			deps = []store.Deploy{dep}
		}
	} else if host, err = s.d.UploadHost(p, u); err == nil {
		s.closing.RLock()
		if err = errClosedMeanwhile; !closedMeanwhile(ctx) {
			deps, err = s.d.PreparePreview(r.Context(), p.ID, deploy.PreviewDeploy{Upload: &u})
		}
		s.closing.RUnlock()
	}
	if errors.Is(err, errClosedMeanwhile) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil { // a deletion of the project may have begun just now
		writeFailed(w, "prepare upload", err)
		return
	}
	refuse := func(why string) {
		for _, dep := range deps {
			dep.Status, dep.Error = "failed", why
			if err := s.st.UpdateDeploy(dep); err != nil {
				slog.Warn("record a deploy that did not run", "deploy", dep.ID, "err", err)
			}
		}
	}
	ids := make([]string, len(deps))
	for i, dep := range deps {
		ids[i] = dep.ID
	}
	// Nothing runs without its audit entry.
	if err := s.audit(r, tok, uploadAction, target+" environment="+environment+" deploys="+strings.Join(ids, ",")); err != nil {
		refuse("audit write failed")
		internal(w, "audit", err)
		return
	}
	running = s.spawn(func() {
		defer done()
		s.runUpload(p, slices.Clone(deps), !prod)
	})
	if !running {
		refuse("server shutting down")
		writeErr(w, http.StatusServiceUnavailable, "server shutting down")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"deploys": deps, "host": host})
}

func (s *Server) uploadDiskLow(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(refusedGrace)) // see upload
	w.Header().Set("Retry-After", "60")
	writeErr(w, http.StatusServiceUnavailable, deploy.ErrDiskLow.Error())
}

// runUpload runs the deploys of one upload side by side.
func (s *Server) runUpload(p store.Project, deps []store.Deploy, preview bool) {
	var wg sync.WaitGroup
	for i := range deps {
		wg.Go(func() {
			var err error
			if deps[i], err = s.d.ExecuteUpload(s.ctx, deps[i]); err != nil { // errors from Execute are redacted
				slog.Warn("deploy failed", "deploy", deps[i].ID, "err", err)
			}
		})
	}
	wg.Wait()
	if !preview {
		return
	}
	if s.Settle != nil {
		s.Settle(s.ctx, p, deps)
	} else if err := s.d.SettlePreview(s.ctx, deps); err != nil {
		slog.Warn("stop services a preview no longer has", "project", p.Name, "err", err)
	}
}
