package api

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

// closePreview closes one preview of a project for good, as if its branch had
// been deleted: containers, images, databases, disks, and the builds and uploads
// going on. The next push or upload makes it again, empty. For a preview that is
// closed already it goes over what may be left.
func (s *Server) closePreview(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	pv, err := s.st.GetPreview(p.TeamID, p.ID, r.PathValue("preview"))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "preview not found")
		return
	}
	if err != nil {
		internal(w, "get preview", err)
		return
	}
	if err := s.audit(r, tok, "previews:teardown", p.Name+" preview="+pv.Label+" reason=closed by hand"); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.markClosed(pv, func() error { return s.st.ClosePreview(actor(r, tok, store.RoleMember), p.ID, pv.ID) }); err != nil {
		writeFailed(w, "close preview", err)
		return
	}
	s.tearDown(w, p, pv)
}

// closeBoxPreview closes a preview of any team for the box owner, named by its
// label, but only one that holds up a low disk: those are all they are told of.
func (s *Server) closeBoxPreview(w http.ResponseWriter, r *http.Request, tok store.Token) {
	label := r.PathValue("preview")
	var disk deploy.DiskStatus
	if s.Disk != nil {
		disk, _ = s.Disk()
	}
	if !disk.Low || !slices.ContainsFunc(disk.Previews, func(x deploy.DiskPreview) bool { return x.Preview == label }) {
		writeErr(w, http.StatusNotFound, "no preview of this name holds up the disk now")
		return
	}
	rt, err := s.st.Route(label) // held by its preview for good
	var pv store.Preview
	var p store.Project
	if err == nil {
		pv, err = s.st.PreviewByID(rt.PreviewID)
	}
	if err == nil {
		p, err = s.st.ProjectByID(pv.ProjectID)
	}
	if err != nil {
		writeFailed(w, "find preview", err)
		return
	}
	target := p.Name + " preview=" + pv.Label + " reason=closed by the box owner"
	err = s.audit(r, tok, "previews:teardown", target)
	if err == nil && p.TeamID != tok.TeamID {
		err = s.st.Audit(store.AuditEntry{TeamID: p.TeamID, Actor: "box owner", Action: "previews:teardown", Target: target})
	}
	if err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.markClosed(pv, func() error { return s.st.ClosePreviewForBox(actor(r, tok, store.RoleOwner), p.ID, pv.ID) }); err != nil {
		writeFailed(w, "close preview", err)
		return
	}
	s.tearDown(w, p, pv)
}

// markClosed runs write, which marks pv closed, and cancels the uploads still
// being sent to it: they would make it again. Its builds end in TeardownPreview.
func (s *Server) markClosed(pv store.Preview, write func() error) error {
	s.closing.Lock()
	defer s.closing.Unlock()
	if err := write(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for cancel := range s.sending[previewKey(pv.ProjectID, pv.Branch)] {
		(*cancel)(errClosedMeanwhile)
	}
	return nil
}

// tearDown removes what pv, which is marked closed, has. It answers at once: a
// build that is cancelled can take a while to end.
func (s *Server) tearDown(w http.ResponseWriter, p store.Project, pv store.Preview) {
	if !s.spawn(func() {
		if err := s.d.TeardownPreview(s.ctx, pv.ID); err != nil {
			slog.Error("close a preview; close it again to go on", "project", p.Name, "preview", pv.Label, "err", err)
		}
		if s.PreviewClosed != nil {
			s.PreviewClosed(s.ctx, p, pv)
		}
	}) {
		writeErr(w, http.StatusServiceUnavailable, "server shutting down; close the preview again once it is back")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}
