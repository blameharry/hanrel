package api

import (
	"errors"
	"net/http"

	"github.com/blameharry/hanrel/internal/data"
	"github.com/blameharry/hanrel/internal/store"
)

// listVolumes lists the volumes a database has set aside.
func (s *Server) listVolumes(w http.ResponseWriter, r *http.Request, tok store.Token) {
	_, db, ok := s.database(w, r, tok)
	if !ok {
		return
	}
	m, ok := s.manager(w)
	if !ok {
		return
	}
	vs, err := m.AsideVolumes(r.Context(), db)
	if err != nil {
		internal(w, "list volumes", err)
		return
	}
	writeJSON(w, http.StatusOK, vs)
}

// deleteVolume deletes one of them with what it holds.
func (s *Server) deleteVolume(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, db, ok := s.database(w, r, tok)
	if !ok {
		return
	}
	m, ok := s.manager(w)
	if !ok {
		return
	}
	name := r.PathValue("volume")
	if !data.OwnVolume(db, name) {
		writeErr(w, http.StatusNotFound, "volume not found")
		return
	}
	if err := s.audit(r, tok, "databases:delete-volume", p.Name+"/"+db.Name+" volume="+name); err != nil {
		internal(w, "audit", err)
		return
	}
	switch err := m.DeleteVolume(r.Context(), actor(r, tok, store.RoleOwner), db, name); {
	case errors.Is(err, data.ErrInUse), errors.Is(err, data.ErrLastCopy), errors.Is(err, store.ErrDeleting):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, store.ErrBusy):
		writeErr(w, http.StatusConflict, "hanrel is at work on this database; try again when that is done")
	case err != nil:
		writeFailed(w, "delete volume", err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
