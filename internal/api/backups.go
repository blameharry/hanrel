package api

import (
	"errors"
	"net/http"

	"github.com/blameharry/hanrel/internal/data"
	"github.com/blameharry/hanrel/internal/s3"
	"github.com/blameharry/hanrel/internal/store"
)

func (s *Server) backupRoutes() {
	const base = "/api/projects/{name}"
	s.route("GET "+base+"/databases/{db}/backups", "databases:read", s.listBackups)
	s.route("POST "+base+"/databases/{db}/backups", "databases:write", s.createBackup)
	s.route("POST "+base+"/databases/{db}/restore", "databases:delete", fresh(s.restoreDatabase))
	s.route("GET "+base+"/databases/{db}/restores", "databases:read", s.listRestores)
	s.route("GET "+base+"/databases/{db}/volumes", "databases:read", s.listVolumes)
	s.route("DELETE "+base+"/databases/{db}/volumes/{volume}", "databases:delete", fresh(s.deleteVolume))
	s.route("GET "+base+"/backups", "databases:read", s.listBackups)
	s.route("DELETE "+base+"/backups/{id}", "databases:delete", fresh(s.deleteBackup))
	s.route("GET /api/backups", "databases:read", s.listKeptBackups)
	s.route("DELETE /api/backups/{id}", "databases:delete", fresh(s.deleteKeptBackup))
	s.route("GET "+base+"/backup-target", "databases:read", s.getBackupTarget)
	s.route("PUT "+base+"/backup-target", "backups:target", fresh(s.setBackupTarget))
	s.route("DELETE "+base+"/backup-target", "backups:target", fresh(s.deleteBackupTarget))
}

// listBackups lists one database's backups, or the project's, which include
// those of databases deleted since.
func (s *Server) listBackups(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	id := ""
	if ref := r.PathValue("db"); ref != "" {
		db, ok := s.databaseByRef(w, p, ref)
		if !ok {
			return
		}
		id = db.ID
	}
	bs, err := s.st.ListBackups(p.ID, id)
	if err != nil {
		internal(w, "list backups", err)
		return
	}
	writeJSON(w, http.StatusOK, bs)
}

func (s *Server) createBackup(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, db, ok := s.database(w, r, tok)
	if !ok {
		return
	}
	m, ok := s.manager(w)
	if !ok {
		return
	}
	if err := s.audit(r, tok, "databases:backup", p.Name+"/"+db.Name); err != nil {
		internal(w, "audit", err)
		return
	}
	b, err := m.Backup(actor(r, tok, store.RoleMember), db)
	if err != nil {
		writeFailed(w, "back up database", err)
		return
	}
	writeJSON(w, http.StatusAccepted, b)
}

func (s *Server) backup(w http.ResponseWriter, p store.Project, id string) (store.Backup, bool) {
	b, err := s.st.GetBackup(p.ID, id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "backup not found")
		return store.Backup{}, false
	}
	if err != nil {
		internal(w, "get backup", err)
		return store.Backup{}, false
	}
	return b, true
}

// restoreDatabase replaces a database's contents, in the background; the
// database's status and error say how it went.
func (s *Server) restoreDatabase(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, db, ok := s.database(w, r, tok)
	if !ok {
		return
	}
	m, ok := s.manager(w)
	if !ok {
		return
	}
	var in struct {
		Backup  string `json:"backup"`
		Confirm string `json:"confirm"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	if in.Confirm != db.Name {
		writeErr(w, http.StatusBadRequest, "this replaces everything in the database; repeat with \"confirm\": \""+db.Name+"\"")
		return
	}
	b, ok := s.backup(w, p, in.Backup)
	if !ok {
		return
	}
	if err := s.audit(r, tok, "databases:restore", p.Name+"/"+db.Name+" backup="+b.ID); err != nil {
		internal(w, "audit", err)
		return
	}
	job, err := m.RestoreBackup(actor(r, tok, store.RoleOwner), db, b)
	if errors.Is(err, data.ErrVersion) {
		writeErr(w, http.StatusBadRequest, "backup: "+err.Error())
		return
	}
	if err != nil {
		writeFailed(w, "restore database", err)
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

func (s *Server) listRestores(w http.ResponseWriter, r *http.Request, tok store.Token) {
	_, db, ok := s.database(w, r, tok)
	if !ok {
		return
	}
	rs, err := s.st.ListRestores(db.ID)
	if err != nil {
		internal(w, "list restores", err)
		return
	}
	writeJSON(w, http.StatusOK, rs)
}

func (s *Server) deleteBackup(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	m, ok := s.manager(w)
	if !ok {
		return
	}
	b, ok := s.backup(w, p, r.PathValue("id"))
	if !ok {
		return
	}
	if err := s.audit(r, tok, "backups:delete", p.Name+"/"+b.DatabaseName+" backup="+b.ID); err != nil {
		internal(w, "audit", err)
		return
	}
	err := m.DeleteBackup(r.Context(), actor(r, tok, store.RoleOwner), b)
	if te := (*data.TargetError)(nil); errors.As(err, &te) {
		writeErr(w, http.StatusBadGateway, te.Error())
		return
	}
	if err != nil {
		writeFailed(w, "delete backup", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// listKeptBackups lists the backups of the team's deleted projects. A token
// of one project sees none: they are no longer that project's.
func (s *Server) listKeptBackups(w http.ResponseWriter, _ *http.Request, tok store.Token) {
	if tok.ProjectID != "" {
		writeJSON(w, http.StatusOK, []store.Backup{})
		return
	}
	bs, err := s.st.KeptBackups(tok.TeamID)
	if err != nil {
		internal(w, "list kept backups", err)
		return
	}
	writeJSON(w, http.StatusOK, bs)
}

// keptBackup finds a backup of a deleted project of tok's team; ErrNotFound
// for a token of one project.
func (s *Server) keptBackup(tok store.Token, id string) (store.Backup, error) {
	if tok.ProjectID != "" {
		return store.Backup{}, store.ErrNotFound
	}
	return s.st.KeptBackup(tok.TeamID, id)
}

func (s *Server) deleteKeptBackup(w http.ResponseWriter, r *http.Request, tok store.Token) {
	b, err := s.keptBackup(tok, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "backup not found")
		return
	}
	if err != nil {
		internal(w, "get kept backup", err)
		return
	}
	m, ok := s.manager(w)
	if !ok {
		return
	}
	drop, note := m.DeleteBackup, ""
	if r.URL.Query().Get("keepCopy") == "true" {
		drop, note = m.ForgetBackup, " keepCopy=true"
	}
	if err := s.audit(r, tok, "backups:delete", b.ProjectName+"/"+b.DatabaseName+" backup="+b.ID+note); err != nil {
		internal(w, "audit", err)
		return
	}
	err = drop(r.Context(), actor(r, tok, store.RoleOwner), b)
	if te := (*data.TargetError)(nil); errors.As(err, &te) {
		writeErr(w, http.StatusBadGateway, te.Error()+". Repeat with keepCopy=true to leave the copy in the bucket")
		return
	}
	if err != nil {
		writeFailed(w, "delete kept backup", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) getBackupTarget(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	t, err := s.st.GetBackupTarget(p.ID)
	if err != nil {
		writeFailed(w, "get backup target", err)
		return
	}
	writeJSON(w, http.StatusOK, t) // the secret is not part of its JSON
}

// setBackupTarget stores a bucket after writing to it and cleaning up.
func (s *Server) setBackupTarget(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	m, ok := s.manager(w)
	if !ok {
		return
	}
	var in struct {
		Endpoint  string `json:"endpoint"`
		Region    string `json:"region"`
		Bucket    string `json:"bucket"`
		Prefix    string `json:"prefix"`
		AccessKey string `json:"accessKey"`
		SecretKey string `json:"secretKey"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	t := s3.Target{Endpoint: in.Endpoint, Region: in.Region, Bucket: in.Bucket, Prefix: in.Prefix, AccessKey: in.AccessKey, SecretKey: in.SecretKey}
	if err := t.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.audit(r, tok, "backups:target", p.Name+" endpoint="+in.Endpoint+" bucket="+in.Bucket+" prefix="+in.Prefix); err != nil {
		internal(w, "audit", err)
		return
	}
	err := m.SetTarget(r.Context(), actor(r, tok, store.RoleOwner), p.ID, t)
	if te := (*data.TargetError)(nil); errors.As(err, &te) {
		writeErr(w, http.StatusBadRequest, "could not write to and clean up in the bucket: "+te.Error())
		return
	}
	if err != nil {
		writeFailed(w, "set backup target", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteBackupTarget(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	t, err := s.st.GetBackupTarget(p.ID)
	if err != nil {
		writeFailed(w, "get backup target", err)
		return
	}
	if err := s.audit(r, tok, "backups:target", p.Name+" removed endpoint="+t.Endpoint+" bucket="+t.Bucket); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.st.DeleteBackupTarget(actor(r, tok, store.RoleOwner), p.ID); err != nil {
		writeFailed(w, "delete backup target", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
