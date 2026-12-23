package api

import (
	"net/http"
	"time"

	"github.com/blameharry/hanrel/internal/store"
)

// Leftover is a volume no row of the database has, as after an older hanrel.db
// was put back. hanrel leaves it alone.
type Leftover struct {
	Volume string `json:"volume"`
	// Project is the name of the project it was made for, "" if not on record.
	Project   string    `json:"project"`
	SizeBytes *int64    `json:"sizeBytes"` // nil if Docker does not know
	CreatedAt time.Time `json:"createdAt"`
}

// leftovers names projects of every team, those that are gone too, so it is
// for the box owner.
func (s *Server) leftovers(w http.ResponseWriter, r *http.Request, tok store.Token) {
	out := []Leftover{}
	if s.Leftovers != nil {
		var err error
		if out, err = s.Leftovers(r.Context()); err != nil {
			internal(w, "leftovers", err)
			return
		}
		if !s.stillAllowed(w, r, tok, store.RoleOwner) { // Docker takes a while to size them
			return
		}
	}
	writeJSON(w, http.StatusOK, out)
}
