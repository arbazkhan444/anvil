package server

import "net/http"

// GET /api/code/stats — the code-mode dashboard counts. The route is
// registered by server.go; this handler only implements the endpoint.
func (s *Server) codeStats(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	stats, err := pg.CodeStats(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, stats)
}
