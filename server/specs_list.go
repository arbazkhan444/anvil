package server

import (
	"net/http"
	"strconv"
	"strings"
)

// Specs overview API: every live task's spec in one list. The per-task route
// carries the full spec; this one only needs the summary fields the panel shows.

const (
	specsListDefaultLimit = 50
	specsListMaxLimit     = 200
)

// listSpecs serves GET /api/specs?status=&limit=. A bad filter is a client
// error, not an empty result, so a typo cannot read as "no specs".
func (s *Server) listSpecs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	status := strings.TrimSpace(q.Get("status"))
	switch status {
	case "", "draft", "approved", "superseded":
	default:
		writeErr(w, http.StatusBadRequest, "invalid spec status")
		return
	}
	limit := specsListDefaultLimit
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > specsListMaxLimit {
			writeErr(w, http.StatusBadRequest, "limit must be between 1 and 200")
			return
		}
		limit = n
	}
	pg := s.pg(w)
	if pg == nil {
		return
	}
	specs, err := pg.ListSpecs(r.Context(), status, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"specs": specs})
}
