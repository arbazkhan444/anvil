package server

import (
	"net/http"
	"os"
	"strings"
)

// productModeValue is the deployment's product pack. "code" (the default) hides
// the pentest surfaces in the console; "pentest" keeps the upstream behavior.
// An unknown value falls back to code, so a typo cannot silently re-expose the
// pentest UI.
func (s *Server) productModeValue() string {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("ANVIL_PRODUCT_MODE")), "pentest") {
		return "pentest"
	}
	return "code"
}

// pentestBlocked reports whether a pentest-domain request must be refused in
// this deployment. Mode "code" (the default) hides and refuses the pentest
// surfaces; an explicit ANVIL_PRODUCT_MODE=pentest keeps the upstream behavior.
func (s *Server) pentestBlocked() bool { return s.productModeValue() != "pentest" }

// GET /api/product — public deployment metadata the shell needs before it can
// filter navigation. It carries no instance-specific data.
func (s *Server) getProduct(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"mode": s.productModeValue()})
}
