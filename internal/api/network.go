package api

import (
	"net/http"

	"github.com/blameharry/hanrel/internal/store"
)

// Network is how the box is reached. Every value is fixed at serve start.
type Network struct {
	// Mode is "public", or "internal" for a box the internet cannot reach:
	// certificates by DNS-01 only, and GitHub is polled.
	Mode          string `json:"mode"`
	BaseDomain    string `json:"baseDomain"`
	PreviewDomain string `json:"previewDomain"`
	TLS           bool   `json:"tls"`
	// DNSProvider is "" without one: no wildcard, so no HTTPS previews.
	DNSProvider string `json:"dnsProvider"`
	// GitHub is "webhook" or "poll".
	GitHub string `json:"github"`
}

// network is box wide and holds nothing of any team, so every token with
// projects:read may see it.
func (s *Server) network(w http.ResponseWriter, _ *http.Request, _ store.Token) {
	writeJSON(w, http.StatusOK, s.Network)
}
