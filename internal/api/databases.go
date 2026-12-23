package api

import (
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/blameharry/hanrel/internal/data"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

func (s *Server) databaseRoutes() {
	const base = "/api/projects/{name}"
	s.route("GET "+base+"/databases", "databases:read", s.listDatabases)
	s.route("POST "+base+"/databases", "databases:write", s.createDatabase)
	s.route("GET "+base+"/databases/{db}", "databases:read", s.getDatabase)
	s.route("PATCH "+base+"/databases/{db}", "databases:write", s.updateDatabase)
	s.route("DELETE "+base+"/databases/{db}", "databases:delete", s.deleteDatabase)
	s.backupRoutes()
	s.route("GET "+base+"/services/{service}/links", "databases:read", s.listLinks)
	s.route("PUT "+base+"/services/{service}/links/{key}", "databases:write", s.setLink)
	s.route("DELETE "+base+"/services/{service}/links/{key}", "databases:write", s.deleteLink)
}

// database resolves the {db} path value (a name or ID) inside the project
// {name} names. It writes a 404 (or 500) and returns false otherwise.
func (s *Server) database(w http.ResponseWriter, r *http.Request, tok store.Token) (store.Project, store.Database, bool) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return store.Project{}, store.Database{}, false
	}
	db, ok := s.databaseByRef(w, p, r.PathValue("db"))
	return p, db, ok
}

func (s *Server) databaseByRef(w http.ResponseWriter, p store.Project, ref string) (store.Database, bool) {
	db, err := s.st.GetDatabase(p.ID, ref)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "database not found")
		return store.Database{}, false
	}
	if err != nil {
		internal(w, "get database", err)
		return store.Database{}, false
	}
	return db, true
}

// manager answers 503 while the server runs without managed databases.
func (s *Server) manager(w http.ResponseWriter) (*data.Manager, bool) {
	if s.Data == nil {
		writeErr(w, http.StatusServiceUnavailable, "managed databases are not available")
	}
	return s.Data, s.Data != nil
}

// databaseEditable refuses a change to a database hanrel.yaml declares, or one
// that is going away.
func databaseEditable(w http.ResponseWriter, db store.Database) bool {
	switch {
	case db.ManagedBy != "":
		writeErr(w, http.StatusConflict, "this database is declared in hanrel.yaml; change it there")
	case db.Status == store.DBDeleting:
		writeErr(w, http.StatusConflict, store.ErrDeleting.Error())
	default:
		return true
	}
	return false
}

// writeFailed answers for a refused or failed store write. ErrNotFound is what
// the write's own permission check reports: the token was revoked, or the
// object went away, after the request began.
func writeFailed(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not found")
	case errors.Is(err, validate.ErrInvalid):
		writeErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, store.ErrManaged):
		writeErr(w, http.StatusConflict, "hanrel.yaml sets this env var; change it there")
	case errors.Is(err, store.ErrBusy):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, store.ErrTooMany):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, store.ErrExists):
		writeErr(w, http.StatusConflict, "name: the project already has a service or database with this name")
	default:
		internal(w, what, err)
	}
}

func (s *Server) listDatabases(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	dbs, err := s.st.ListDatabases(p.ID)
	if err != nil {
		internal(w, "list databases", err)
		return
	}
	writeJSON(w, http.StatusOK, dbs)
}

func (s *Server) getDatabase(w http.ResponseWriter, r *http.Request, tok store.Token) {
	if _, db, ok := s.database(w, r, tok); ok {
		writeJSON(w, http.StatusOK, db)
	}
}

func (s *Server) createDatabase(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, ok := s.project(w, r, tok)
	if !ok {
		return
	}
	m, ok := s.manager(w)
	if !ok {
		return
	}
	var in struct {
		Name    string               `json:"name"`
		Engine  string               `json:"engine"`
		Version string               `json:"version"`
		Config  store.DatabaseConfig `json:"config"`
		// Services get the database's URL in their env. Absent is the primary
		// service, [] is none.
		Services *[]string `json:"services"`
		// RestoreFrom fills the new database from a backup of the project.
		RestoreFrom string `json:"restoreFrom"`
	}
	if !decode(w, r, &in, false) {
		return
	}
	if err := validate.ServiceName(in.Name); err != nil {
		writeErr(w, http.StatusBadRequest, "name: must be a DNS label: 1 to 63 of [a-z0-9-], not starting or ending with '-', and not \"localhost\"")
		return
	}
	version, err := store.DatabaseVersion(in.Engine, in.Version)
	if err == nil {
		err = in.Config.Validate()
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var ids []string
	if in.Services == nil {
		svc, err := s.st.PrimaryService(p.ID)
		if err != nil {
			internal(w, "primary service", err)
			return
		}
		ids = []string{svc.ID}
	} else {
		for _, ref := range *in.Services {
			svc, err := s.st.GetService(p.ID, ref)
			if errors.Is(err, store.ErrNotFound) {
				writeErr(w, http.StatusBadRequest, "services: the project has no such service")
				return
			}
			if err != nil {
				internal(w, "get service", err)
				return
			}
			ids = append(ids, svc.ID)
		}
	}
	if err := s.audit(r, tok, "databases:create", p.Name+"/"+in.Name+" engine="+in.Engine+" version="+version); err != nil {
		internal(w, "audit", err)
		return
	}
	db, err := m.Create(tok, store.Database{ProjectID: p.ID, Name: in.Name, Engine: in.Engine, Version: version, Config: in.Config, RestoreFrom: in.RestoreFrom}, ids)
	if errors.Is(err, data.ErrVersion) {
		writeErr(w, http.StatusBadRequest, "restoreFrom: "+err.Error())
		return
	}
	if err != nil {
		writeFailed(w, "create database", err)
		return
	}
	out := struct {
		store.Database
		// NotLinked says which of the services asked for do not get its URL,
		// and why.
		NotLinked []string `json:"notLinked"`
	}{db, []string{}}
	key := store.DefaultLinkKey(db.Engine)
	for _, id := range ids {
		why, err := s.notLinked(p.ID, id, key, db.ID)
		if err != nil {
			internal(w, "read links", err)
			return
		}
		if why != "" {
			out.NotLinked = append(out.NotLinked, why)
		}
	}
	writeJSON(w, http.StatusAccepted, out)
}

// notLinked says why a service does not get database dbID's URL as key, ""
// if it does.
func (s *Server) notLinked(projectID, serviceID, key, dbID string) (string, error) {
	svc, err := s.st.GetService(projectID, serviceID)
	if err != nil {
		return "", err
	}
	links, err := s.st.ServiceLinks(serviceID)
	if err != nil {
		return "", err
	}
	for _, l := range links {
		if l.Key == key && l.Database.ID != dbID {
			return svc.Name + ": " + key + " is linked to database " + l.Database.Name + " already; link this one under another key", nil
		}
	}
	env, err := s.st.Env(serviceID, store.EnvProduction)
	if err != nil {
		return "", err
	}
	if _, ok := env[key]; ok {
		return svc.Name + ": its env has a " + key + " set by hand, which wins over the link", nil
	}
	return "", nil
}

// updateDatabase changes the settings the body names and keeps the rest. The
// database restarts with a changed limit. Of one hanrel.yaml declares only the
// retention can change here, since a file may raise but never lower it. Lowering
// it deletes backups, so that needs the action for deleting.
func (s *Server) updateDatabase(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, db, ok := s.database(w, r, tok)
	if !ok {
		return
	}
	m, ok := s.manager(w)
	if !ok {
		return
	}
	was := db.Config
	if !decode(w, r, &db.Config, false) { // into the current config: absent fields stay
		return
	}
	others := db.Config
	others.Backups = was.Backups
	if (db.ManagedBy == "" || others != was || db.Status == store.DBDeleting) && !databaseEditable(w, db) {
		return
	}
	if err := db.Config.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, "config: "+err.Error())
		return
	}
	target := p.Name + "/" + db.Name
	if db.Config.Kept() < was.Kept() {
		if !slices.Contains(tok.Actions, "databases:delete") {
			writeErr(w, http.StatusForbidden, "token lacks databases:delete: keeping fewer backups deletes the oldest")
			return
		}
		target += fmt.Sprintf(" backups=%d was=%d", db.Config.Kept(), was.Kept())
	}
	if err := s.audit(r, tok, "databases:update", target); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := m.Configure(tok, db, db.Config); err != nil {
		writeFailed(w, "update database", err)
		return
	}
	writeJSON(w, http.StatusAccepted, db)
}

func (s *Server) deleteDatabase(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, db, ok := s.database(w, r, tok)
	// One already being deleted may be asked again: its final backup may have
	// failed, which stops the deletion.
	if !ok || (db.Status != store.DBDeleting && !databaseEditable(w, db)) {
		return
	}
	m, ok := s.manager(w)
	if !ok {
		return
	}
	if r.URL.Query().Get("confirm") != db.Name {
		writeErr(w, http.StatusBadRequest, "this deletes the database and its data; repeat with confirm="+db.Name)
		return
	}
	skip, target := r.URL.Query().Get("skipFinalBackup") == "true", p.Name+"/"+db.Name
	if skip {
		target += " skipFinalBackup=true"
	}
	if err := s.audit(r, tok, "databases:delete", target); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := m.Delete(tok, db, skip); err != nil {
		writeFailed(w, "delete database", err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) listLinks(w http.ResponseWriter, r *http.Request, tok store.Token) {
	_, svc, ok := s.service(w, r, tok)
	if !ok {
		return
	}
	links, err := s.st.ServiceLinks(svc.ID)
	if err != nil {
		internal(w, "list links", err)
		return
	}
	writeJSON(w, http.StatusOK, links)
}

// setLink applies at the service's next deploy, like an env var.
func (s *Server) setLink(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, svc, ok := s.service(w, r, tok)
	if !ok {
		return
	}
	var in struct {
		Database string `json:"database"`
		Property string `json:"property"` // "" is url
	}
	if !decode(w, r, &in, false) {
		return
	}
	if in.Property == "" {
		in.Property = "url"
	}
	key := r.PathValue("key")
	if err := validate.EnvKey(key); err != nil {
		writeErr(w, http.StatusBadRequest, "key: "+err.Error())
		return
	}
	db, ok := s.databaseByRef(w, p, in.Database)
	if !ok {
		return
	}
	if err := s.audit(r, tok, "databases:link", auditName(p, svc)+"/"+key+" database="+db.Name); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.st.SetLink(tok, svc, db, key, in.Property); err != nil {
		writeFailed(w, "link database", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteLink(w http.ResponseWriter, r *http.Request, tok store.Token) {
	p, svc, ok := s.service(w, r, tok)
	if !ok {
		return
	}
	key := r.PathValue("key")
	if err := validate.EnvKey(key); err != nil {
		writeErr(w, http.StatusBadRequest, "key: "+err.Error())
		return
	}
	if err := s.audit(r, tok, "databases:unlink", auditName(p, svc)+"/"+key); err != nil {
		internal(w, "audit", err)
		return
	}
	if err := s.st.DeleteLink(tok, svc, key); err != nil {
		writeFailed(w, "unlink database", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
