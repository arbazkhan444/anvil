package server

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/arbaz-wft/anvil/db"
	"github.com/arbaz-wft/anvil/evidence"
)

// Code-task verification API: the approved spec, the Domain selector, and the
// artifacts and results of executed checks (ANV-030/ANV-033). Routes are
// registered by server.go; these handlers only implement the endpoints.

const maxTaskSpecRequestBytes = 256 << 10

// verificationListResponse is the Checks tab payload: the task's spec (nil when
// none was drafted), every run in creation order, the checkout head the runs
// were produced from, and the task's current domain.
type verificationListResponse struct {
	Spec     *db.Spec             `json:"spec"`
	Runs     []db.VerificationRun `json:"runs"`
	Checkout verificationCheckout `json:"checkout"`
	Domain   string               `json:"domain"`
}

type verificationCheckout struct {
	HeadSHA string `json:"head_sha"`
}

// verificationTask validates the numeric task id and confirms the task exists.
// Every handler answers 400 for a bad id and 404 for an unknown task.
func (s *Server) verificationTask(w http.ResponseWriter, r *http.Request) (*db.DB, int64, bool) {
	pg := s.pg(w)
	if pg == nil {
		return nil, 0, false
	}
	id, ok := verificationTaskID(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "invalid task id")
		return nil, 0, false
	}
	task, err := pg.GetTask(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return nil, 0, false
	}
	if task == nil {
		writeErr(w, http.StatusNotFound, "task not found")
		return nil, 0, false
	}
	return pg, id, true
}

// verificationTaskID parses the {id} path value. Only positive numeric ids
// exist, so anything else is a client error rather than an empty lookup.
func verificationTaskID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// normalizeTaskDomain lowercases and trims a domain and accepts only the packs
// the worker knows; a typo must not silently select the wrong tool policy.
func normalizeTaskDomain(raw string) (string, error) {
	domain := strings.ToLower(strings.TrimSpace(raw))
	if domain != "pentest" && domain != "code" {
		return "", fmt.Errorf("invalid task domain %q", domain)
	}
	return domain, nil
}

// normalizeAcceptance trims criterion ids and text and refuses an empty or
// duplicated id before the database sees it, so the error names the field.
func normalizeAcceptance(in []db.AcceptanceCriterion) ([]db.AcceptanceCriterion, error) {
	if len(in) == 0 {
		return []db.AcceptanceCriterion{}, nil
	}
	out := make([]db.AcceptanceCriterion, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, c := range in {
		c.ID = strings.TrimSpace(c.ID)
		if c.ID == "" {
			return nil, errors.New("every acceptance criterion needs an id")
		}
		if _, dup := seen[c.ID]; dup {
			return nil, fmt.Errorf("duplicate acceptance criterion id %q", c.ID)
		}
		seen[c.ID] = struct{}{}
		c.Text = strings.TrimSpace(c.Text)
		if c.Text == "" {
			return nil, fmt.Errorf("acceptance criterion %q has no text", c.ID)
		}
		c.TestHint = strings.TrimSpace(c.TestHint)
		out = append(out, c)
	}
	return out, nil
}

func (s *Server) listTaskVerifications(w http.ResponseWriter, r *http.Request) {
	pg, taskID, ok := s.verificationTask(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	spec, err := pg.SpecByTask(ctx, taskID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	runs, err := pg.ListVerificationRuns(ctx, taskID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	checkout, err := pg.CheckoutByTask(ctx, strconv.FormatInt(taskID, 10))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	domain, err := pg.TaskDomain(ctx, taskID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := verificationListResponse{Spec: spec, Runs: runs, Domain: domain}
	if checkout != nil {
		out.Checkout.HeadSHA = checkout.HeadSHA
	}
	writeJSON(w, http.StatusOK, out)
}

// getVerificationEvidence streams one run's stored artifact. A run of another
// task, or one without evidence, answers 404 instead of leaking the blob.
func (s *Server) getVerificationEvidence(w http.ResponseWriter, r *http.Request) {
	pg, taskID, ok := s.verificationTask(w, r)
	if !ok {
		return
	}
	runID, err := strconv.ParseInt(r.PathValue("run"), 10, 64)
	if err != nil || runID <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid run id")
		return
	}
	runs, err := pg.ListVerificationRuns(r.Context(), taskID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var run *db.VerificationRun
	for i := range runs {
		if runs[i].ID == runID {
			run = &runs[i]
			break
		}
	}
	if run == nil {
		writeErr(w, http.StatusNotFound, "verification run not found")
		return
	}
	if run.EvidenceID == nil {
		writeErr(w, http.StatusNotFound, "verification run has no evidence")
		return
	}
	rc, ev, err := s.evidenceStore().OpenVerification(r.Context(), *run.EvidenceID)
	if err != nil {
		if errors.Is(err, evidence.ErrVerificationNotFound) || errors.Is(err, fs.ErrNotExist) {
			writeErr(w, http.StatusNotFound, "verification evidence not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rc.Close()
	if ev.TaskID != taskID {
		// The run lookup already scoped by task; this guards a bad row.
		writeErr(w, http.StatusNotFound, "verification evidence not found")
		return
	}
	mediaType := "application/octet-stream"
	// The stored value comes from an agent, so parse it instead of echoing an
	// arbitrary header value back to the browser.
	if parsed, _, err := mime.ParseMediaType(ev.MediaType); err == nil && parsed != "" {
		mediaType = parsed
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", verificationEvidenceFilename(*run, *ev)))
	w.Header().Set("Content-Length", strconv.FormatInt(ev.Size, 10))
	_, _ = io.Copy(w, rc)
}

// verificationEvidenceFilename names the download: the run id identifies it in
// the UI and the media type picks a useful extension.
func verificationEvidenceFilename(run db.VerificationRun, ev db.VerificationEvidence) string {
	kind := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		}
		return '-'
	}, strings.TrimSpace(run.Kind))
	if kind == "" {
		kind = "check"
	}
	return fmt.Sprintf("verification-%d-%s%s", run.ID, kind, verificationMediaExt(ev.MediaType))
}

func verificationMediaExt(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "text/plain":
		return ".log"
	case "text/markdown":
		return ".md"
	case "text/csv":
		return ".csv"
	case "text/html", "application/xhtml+xml":
		return ".html"
	case "application/json":
		return ".json"
	case "application/zip":
		return ".zip"
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/svg+xml":
		return ".svg"
	case "application/pdf":
		return ".pdf"
	}
	return ".bin"
}

func (s *Server) getTaskSpec(w http.ResponseWriter, r *http.Request) {
	pg, taskID, ok := s.verificationTask(w, r)
	if !ok {
		return
	}
	spec, err := pg.SpecByTask(r.Context(), taskID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if spec == nil {
		writeErr(w, http.StatusNotFound, "spec not found")
		return
	}
	writeJSON(w, http.StatusOK, spec)
}

func (s *Server) saveTaskSpec(w http.ResponseWriter, r *http.Request) {
	pg, taskID, ok := s.verificationTask(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxTaskSpecRequestBytes)
	var req struct {
		Problem    string                   `json:"problem"`
		Scope      string                   `json:"scope"`
		Acceptance []db.AcceptanceCriterion `json:"acceptance"`
		TouchList  []string                 `json:"touch_list"`
		Risks      string                   `json:"risks"`
	}
	if err := decode(w, r, &req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			writeErr(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	acceptance, err := normalizeAcceptance(req.Acceptance)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	touch := make([]string, 0, len(req.TouchList))
	for _, path := range req.TouchList {
		if path = strings.TrimSpace(path); path != "" {
			touch = append(touch, path)
		}
	}
	spec, err := pg.UpsertSpec(r.Context(), db.NewSpec{
		TaskID:     taskID,
		Problem:    strings.TrimSpace(req.Problem),
		Scope:      strings.TrimSpace(req.Scope),
		Acceptance: acceptance,
		TouchList:  touch,
		Risks:      strings.TrimSpace(req.Risks),
	})
	switch {
	case errors.Is(err, db.ErrSpecApproved):
		writeErr(w, http.StatusConflict, "spec is already approved")
		return
	case errors.Is(err, db.ErrSpecNotFound):
		// Upsert returns this when an existing spec is not editable (superseded).
		writeErr(w, http.StatusConflict, "spec is not editable")
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, spec)
}

func (s *Server) approveTaskSpec(w http.ResponseWriter, r *http.Request) {
	pg, taskID, ok := s.verificationTask(w, r)
	if !ok {
		return
	}
	spec, err := pg.ApproveSpec(r.Context(), taskID)
	switch {
	case errors.Is(err, db.ErrSpecNotFound):
		writeErr(w, http.StatusNotFound, "spec not found")
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, spec)
}

func (s *Server) setTaskDomain(w http.ResponseWriter, r *http.Request) {
	pg, taskID, ok := s.verificationTask(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	var req struct {
		Domain string `json:"domain"`
	}
	if err := decode(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	domain, err := normalizeTaskDomain(req.Domain)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if domain == "pentest" && s.pentestBlocked() {
		writeErr(w, http.StatusForbidden, "pentest tasks are disabled in this deployment (ANVIL_PRODUCT_MODE=code)")
		return
	}
	if err := pg.SetTaskDomain(r.Context(), taskID, domain); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"domain": domain})
}
