package api

import (
	"errors"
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
)

// uploadTimeout is how long a client may take to send a directory.
var uploadTimeout = 15 * time.Minute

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
	if _, ok := s.project(w, r, tok); !ok {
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
	select {
	case s.uploads <- struct{}{}:
	default:
		w.Header().Set("Retry-After", "30")
		writeErr(w, http.StatusTooManyRequests, "the box is busy with other uploads, try again shortly")
		return
	}
	dir := ""
	done := sync.OnceFunc(func() {
		if dir != "" {
			if err := os.RemoveAll(dir); err != nil {
				slog.Warn("remove upload", "err", err)
			}
		}
		<-s.uploads
	})
	running := false
	defer func() {
		if !running {
			done()
		}
	}()

	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(uploadTimeout))
	var err error
	dir, err = build.Unpack(filepath.Join(s.d.DataDir, "builds"), r.Body)
	_ = rc.SetReadDeadline(time.Time{})
	if _, big := errors.AsType[*http.MaxBytesError](err); big {
		writeErr(w, http.StatusRequestEntityTooLarge, uploadTooLarge)
		return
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
	r, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	tok, _ = r.Context().Value(tokenKey{}).(store.Token)
	if lacks(w, tok, uploadAction) {
		return
	}
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	u := deploy.Upload{Dir: dir, Who: "token " + tok.ID, WhoID: tok.ID}
	if tok.UserID != "" {
		who, err := s.st.UserByID(tok.UserID)
		if err != nil {
			internal(w, "upload user", err)
			return
		}
		u.Who, u.WhoID = who.Email, who.ID
	}
	target, environment := p.Name, store.EnvPreview
	var svc store.Service
	if prod {
		r.SetPathValue("service", service)
		if p, svc, ok = s.service(w, r, tok); !ok {
			return
		}
		target, environment = auditName(p, svc), store.EnvProduction
	}
	if err := s.audit(r, tok, uploadAction, target+" environment="+environment); err != nil {
		internal(w, "audit", err)
		return
	}
	var deps []store.Deploy
	host := ""
	if prod {
		dep, derr := s.d.PrepareUpload(svc, u)
		deps, err = []store.Deploy{dep}, derr
	} else if host, err = s.d.UploadHost(p, u); err == nil {
		deps, err = s.d.PreparePreview(r.Context(), p.ID, deploy.PreviewDeploy{Upload: &u})
	}
	if errors.Is(err, validate.ErrInvalid) {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		internal(w, "prepare upload", err)
		return
	}
	running = s.spawn(func() {
		defer done()
		s.runUpload(p, slices.Clone(deps), !prod)
	})
	if !running {
		for _, dep := range deps {
			dep.Status, dep.Error = "failed", "server shutting down"
			if err := s.st.UpdateDeploy(dep); err != nil {
				slog.Warn("record deploy refused at shutdown", "deploy", dep.ID, "err", err)
			}
		}
		writeErr(w, http.StatusServiceUnavailable, "server shutting down")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"deploys": deps, "host": host})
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
