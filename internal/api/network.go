package api

import (
	"net/http"

	"github.com/blameharry/hanrel/internal/store"
)

// Network is how the box is reached, and whether its egress policy holds.
// All but the latter is fixed at serve start.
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
	// Version is the running release, for signed in users only: it tells an
	// attacker which known bugs apply.
	Version string `json:"version,omitempty"`
	// Egress is "enforced", "failing" (builds and deploys are refused;
	// EgressError says what to do) or "off" (development and CI only).
	Egress      string `json:"egress"`
	EgressError string `json:"egressError"`
}

// network is box wide and holds nothing of any team, so every token with
// projects:read may see it. Only a session gets the version.
func (s *Server) network(w http.ResponseWriter, r *http.Request, _ store.Token) {
	n := s.Network
	if _, ok := sessionOf(r); !ok {
		n.Version = ""
	}
	n.Egress = "off"
	if s.Egress != nil {
		n.Egress, n.EgressError = s.Egress()
	}
	writeJSON(w, http.StatusOK, n)
}
