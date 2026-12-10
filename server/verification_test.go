package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/arbaz-wft/anvil/db"
	"github.com/arbaz-wft/anvil/evidence"
)

func TestVerificationTaskIDValidation(t *testing.T) {
	cases := []struct {
		raw  string
		want int64
		ok   bool
	}{
		{"7", 7, true},
		{"0", 0, false},
		{"-3", 0, false},
		{"", 0, false},
		{"abc", 0, false},
		{"1.5", 0, false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/api/tasks/x/verifications", nil)
		req.SetPathValue("id", tc.raw)
		got, ok := verificationTaskID(req)
		if ok != tc.ok || got != tc.want {
			t.Errorf("verificationTaskID(%q) = %d,%v want %d,%v", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestVerificationDomainNormalization(t *testing.T) {
	for _, raw := range []string{"code", " CODE ", "Pentest", "pentest", "pentest "} {
		if _, err := normalizeTaskDomain(raw); err != nil {
			t.Errorf("normalizeTaskDomain(%q) = %v, want accepted", raw, err)
		}
	}
	if got, err := normalizeTaskDomain(" CODE "); err != nil || got != "code" {
		t.Errorf("normalizeTaskDomain trim = %q,%v", got, err)
	}
	for _, raw := range []string{"", "web", "codex", "pen test"} {
		if _, err := normalizeTaskDomain(raw); err == nil {
			t.Errorf("normalizeTaskDomain(%q) accepted an unknown pack", raw)
		}
	}
}

func TestTaskSpecAcceptanceNormalization(t *testing.T) {
	got, err := normalizeAcceptance([]db.AcceptanceCriterion{
		{ID: " ac-1 ", Text: " build passes ", TestHint: " go build ./... "},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "ac-1" || got[0].Text != "build passes" || got[0].TestHint != "go build ./..." {
		t.Fatalf("normalized criteria = %+v", got)
	}
	empty, err := normalizeAcceptance(nil)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("nil criteria = %+v,%v want empty slice", empty, err)
	}
	cases := map[string][]db.AcceptanceCriterion{
		"missing id":    {{Text: "builds"}},
		"missing text":  {{ID: "ac-1"}},
		"duplicate id":  {{ID: "ac-1", Text: "a"}, {ID: " ac-1 ", Text: "b"}},
		"whitespace id": {{ID: "   ", Text: "a"}},
	}
	for name, in := range cases {
		if _, err := normalizeAcceptance(in); err == nil {
			t.Errorf("%s: accepted invalid criteria %+v", name, in)
		}
	}
}

func TestVerificationEvidenceFilename(t *testing.T) {
	cases := []struct {
		run  db.VerificationRun
		ev   db.VerificationEvidence
		want string
	}{
		{db.VerificationRun{ID: 12, Kind: "unit"}, db.VerificationEvidence{MediaType: "text/plain"}, "verification-12-unit.log"},
		{db.VerificationRun{ID: 3, Kind: "weird kind/x"}, db.VerificationEvidence{MediaType: " IMAGE/PNG "}, "verification-3-weird-kind-x.png"},
		{db.VerificationRun{ID: 4, Kind: ""}, db.VerificationEvidence{MediaType: "application/octet-stream"}, "verification-4-check.bin"},
	}
	for _, tc := range cases {
		if got := verificationEvidenceFilename(tc.run, tc.ev); got != tc.want {
			t.Errorf("filename = %q want %q", got, tc.want)
		}
	}
}

// verificationHandler calls one handler directly, with the path values the
// router would have set. Auth and permissions are the parent's routes.
func callVerificationHandler(h http.HandlerFunc, method, target string, body []byte, pathValues map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	for k, v := range pathValues {
		req.SetPathValue(k, v)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func decodeVerificationJSON[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out
}

func TestTaskSpecAndVerificationHandlers(t *testing.T) {
	skipWithoutDSN(t)
	dsn, _, err := db.DSN()
	if err != nil {
		db.SkipPGUnavailable(t, err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	if err := pg.InitSecrets(""); err != nil {
		t.Fatal(err)
	}
	task, err := pg.CreateTask("verification handlers "+t.Name(), "local fixtures", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.DeleteTask(task.ID)
	taskPath := strconv.FormatInt(task.ID, 10)
	s := &Server{m: &Manager{dir: t.TempDir(), pg: pg, tasks: map[string]*Task{}}}

	// No spec yet.
	if rec := callVerificationHandler(s.getTaskSpec, http.MethodGet, "/api/tasks/"+taskPath+"/spec", nil, map[string]string{"id": taskPath}); rec.Code != http.StatusNotFound {
		t.Fatalf("get missing spec status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Invalid criteria are a client error, not a 500.
	badBody, _ := json.Marshal(map[string]any{
		"problem":    "add checks",
		"acceptance": []map[string]string{{"id": "ac-1", "text": "builds"}, {"id": "ac-1", "text": "tests"}},
	})
	if rec := callVerificationHandler(s.saveTaskSpec, http.MethodPost, "/api/tasks/"+taskPath+"/spec", badBody, map[string]string{"id": taskPath}); rec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate criteria status=%d body=%s", rec.Code, rec.Body.String())
	}

	specBody, _ := json.Marshal(map[string]any{
		"problem":    " add checks to the task panel ",
		"scope":      "server and evidence",
		"acceptance": []map[string]string{{"id": "ac-1", "text": "build passes", "test_hint": "go build ./..."}},
		"touch_list": []string{"server/verification.go", "  "},
		"risks":      "none",
	})
	rec := callVerificationHandler(s.saveTaskSpec, http.MethodPost, "/api/tasks/"+taskPath+"/spec", specBody, map[string]string{"id": taskPath})
	if rec.Code != http.StatusOK {
		t.Fatalf("save spec status=%d body=%s", rec.Code, rec.Body.String())
	}
	saved := decodeVerificationJSON[db.Spec](t, rec)
	if saved.Status != "draft" || saved.Problem != "add checks to the task panel" || len(saved.Acceptance) != 1 || len(saved.TouchList) != 1 {
		t.Fatalf("saved spec = %+v", saved)
	}

	rec = callVerificationHandler(s.getTaskSpec, http.MethodGet, "/api/tasks/"+taskPath+"/spec", nil, map[string]string{"id": taskPath})
	if rec.Code != http.StatusOK {
		t.Fatalf("get spec status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := decodeVerificationJSON[db.Spec](t, rec); got.Problem != saved.Problem {
		t.Fatalf("get spec problem = %q", got.Problem)
	}

	rec = callVerificationHandler(s.approveTaskSpec, http.MethodPost, "/api/tasks/"+taskPath+"/spec/approve", nil, map[string]string{"id": taskPath})
	if rec.Code != http.StatusOK {
		t.Fatalf("approve status=%d body=%s", rec.Code, rec.Body.String())
	}
	if approved := decodeVerificationJSON[db.Spec](t, rec); approved.Status != "approved" || approved.ApprovedAt == nil {
		t.Fatalf("approved spec = %+v", approved)
	}

	// An approved spec is immutable.
	rec = callVerificationHandler(s.saveTaskSpec, http.MethodPost, "/api/tasks/"+taskPath+"/spec", specBody, map[string]string{"id": taskPath})
	if rec.Code != http.StatusConflict {
		t.Fatalf("save approved spec status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Domain control.
	domainBody, _ := json.Marshal(map[string]string{"domain": " CODE "})
	rec = callVerificationHandler(s.setTaskDomain, http.MethodPut, "/api/tasks/"+taskPath+"/domain", domainBody, map[string]string{"id": taskPath})
	if rec.Code != http.StatusOK {
		t.Fatalf("set domain status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := decodeVerificationJSON[map[string]string](t, rec)["domain"]; got != "code" {
		t.Fatalf("domain response = %q", got)
	}
	if stored, err := pg.TaskDomain(context.Background(), task.ID); err != nil || stored != "code" {
		t.Fatalf("stored domain = %q,%v", stored, err)
	}
	badDomain, _ := json.Marshal(map[string]string{"domain": "web"})
	if rec := callVerificationHandler(s.setTaskDomain, http.MethodPut, "/api/tasks/"+taskPath+"/domain", badDomain, map[string]string{"id": taskPath}); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad domain status=%d body=%s", rec.Code, rec.Body.String())
	}

	// List: approved spec, no runs yet, no checkout, code domain.
	rec = callVerificationHandler(s.listTaskVerifications, http.MethodGet, "/api/tasks/"+taskPath+"/verifications", nil, map[string]string{"id": taskPath})
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	list := decodeVerificationJSON[verificationListResponse](t, rec)
	if list.Spec == nil || list.Spec.Status != "approved" || list.Runs == nil || len(list.Runs) != 0 || list.Checkout.HeadSHA != "" || list.Domain != "code" {
		t.Fatalf("list payload = %+v", list)
	}

	// Evidence: store one artifact and attach it to a run.
	store := s.evidenceStore()
	ev, err := store.PutVerification(context.Background(), evidence.VerificationObject{TaskID: task.ID, Kind: "unit", MediaType: "text/plain", Body: []byte("ok\n")})
	if err != nil {
		t.Fatal(err)
	}
	run, err := pg.CreateVerificationRun(context.Background(), db.NewVerificationRun{
		TaskID: task.ID, Kind: "unit", Status: "pass", Command: "go test ./server", DurationMS: 42,
		EvidenceID: &ev.ID, HeadSHA: "abc123",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec = callVerificationHandler(s.getVerificationEvidence, http.MethodGet,
		"/api/tasks/"+taskPath+"/verifications/"+strconv.FormatInt(run.ID, 10)+"/evidence", nil,
		map[string]string{"id": taskPath, "run": strconv.FormatInt(run.ID, 10)})
	if rec.Code != http.StatusOK {
		t.Fatalf("evidence status=%d body=%s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); body != "ok\n" {
		t.Fatalf("evidence body = %q", body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain" {
		t.Fatalf("evidence content type = %q", ct)
	}
	if disp := rec.Header().Get("Content-Disposition"); !strings.Contains(disp, "verification-"+strconv.FormatInt(run.ID, 10)+"-unit.log") {
		t.Fatalf("evidence disposition = %q", disp)
	}

	// A run without evidence and an invalid run id are both 404/400.
	plainRun, err := pg.CreateVerificationRun(context.Background(), db.NewVerificationRun{TaskID: task.ID, Kind: "lint", Status: "skipped"})
	if err != nil {
		t.Fatal(err)
	}
	rec = callVerificationHandler(s.getVerificationEvidence, http.MethodGet,
		"/api/tasks/"+taskPath+"/verifications/"+strconv.FormatInt(plainRun.ID, 10)+"/evidence", nil,
		map[string]string{"id": taskPath, "run": strconv.FormatInt(plainRun.ID, 10)})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("run without evidence status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = callVerificationHandler(s.getVerificationEvidence, http.MethodGet,
		"/api/tasks/"+taskPath+"/verifications/nope/evidence", nil, map[string]string{"id": taskPath, "run": "nope"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid run id status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Evidence attached to another task's run never crosses over.
	other, err := pg.CreateTask("verification handlers other "+t.Name(), "local fixtures", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.DeleteTask(other.ID)
	otherRun, err := pg.CreateVerificationRun(context.Background(), db.NewVerificationRun{
		TaskID: other.ID, Kind: "unit", Status: "pass", EvidenceID: &ev.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	otherPath := strconv.FormatInt(other.ID, 10)
	rec = callVerificationHandler(s.getVerificationEvidence, http.MethodGet,
		"/api/tasks/"+taskPath+"/verifications/"+strconv.FormatInt(otherRun.ID, 10)+"/evidence", nil,
		map[string]string{"id": taskPath, "run": strconv.FormatInt(otherRun.ID, 10)})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("other task run status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Even under its own task id, the evidence row belongs to the first task.
	rec = callVerificationHandler(s.getVerificationEvidence, http.MethodGet,
		"/api/tasks/"+otherPath+"/verifications/"+strconv.FormatInt(otherRun.ID, 10)+"/evidence", nil,
		map[string]string{"id": otherPath, "run": strconv.FormatInt(otherRun.ID, 10)})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-task evidence status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Unknown and malformed task ids.
	rec = callVerificationHandler(s.listTaskVerifications, http.MethodGet, "/api/tasks/999999999/verifications", nil, map[string]string{"id": "999999999"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown task status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = callVerificationHandler(s.getTaskSpec, http.MethodGet, "/api/tasks/nope/spec", nil, map[string]string{"id": "nope"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad task id status=%d body=%s", rec.Code, rec.Body.String())
	}
}
