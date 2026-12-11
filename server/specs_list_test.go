package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/arbaz-wft/anvil/db"
)

func specsListTestServer(pg *db.DB) *Server {
	return &Server{m: &Manager{pg: pg}}
}

func TestSpecsListNoDB(t *testing.T) {
	s := specsListTestServer(nil)
	rec := httptest.NewRecorder()
	s.listSpecs(rec, httptest.NewRequest(http.MethodGet, "/api/specs", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no db: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSpecsListInvalidFilters(t *testing.T) {
	s := specsListTestServer(nil)
	for _, target := range []string{
		"/api/specs?status=bogus",
		"/api/specs?limit=0",
		"/api/specs?limit=201",
		"/api/specs?limit=abc",
	} {
		rec := httptest.NewRecorder()
		s.listSpecs(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}
}

// PG test: needs a PostgreSQL database (ARTEX_PG_DSN); skipped without one.
func TestSpecsListRoundTripPG(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		db.SkipPGUnavailable(t, err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.Close() })
	ctx := context.Background()
	stamp := time.Now().UnixNano()

	codeTask := func(name, description string) *db.Task {
		t.Helper()
		task, err := pg.CreateTaskWithOptions(description, "goal", db.TaskCreateOptions{Name: name, Domain: "code"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
		return task
	}
	draftTask := codeTask(fmt.Sprintf("specs-list-draft-%d", stamp), "draft goal")
	approvedTask := codeTask(fmt.Sprintf("specs-list-approved-%d", stamp), "approved goal")
	unnamedTask := codeTask("", fmt.Sprintf("specs-list-fallback-%d", stamp))
	deletedTask := codeTask(fmt.Sprintf("specs-list-deleted-%d", stamp), "deleted goal")

	if _, err := pg.UpsertSpec(ctx, db.NewSpec{
		TaskID:  draftTask.ID,
		Problem: "the draft problem",
		Scope:   "the draft scope",
		Acceptance: []db.AcceptanceCriterion{
			{ID: "ac-1", Text: "first"},
			{ID: "ac-2", Text: "second"},
		},
		TouchList: []string{"db/verification.go", "server/specs_list.go"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.UpsertSpec(ctx, db.NewSpec{
		TaskID:     approvedTask.ID,
		Problem:    "the approved problem",
		Acceptance: []db.AcceptanceCriterion{{ID: "ac-1", Text: "only"}},
	}); err != nil {
		t.Fatal(err)
	}
	approvedSpec, err := pg.ApproveSpec(ctx, approvedTask.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.UpsertSpec(ctx, db.NewSpec{TaskID: unnamedTask.ID, Problem: "fallback owed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.UpsertSpec(ctx, db.NewSpec{TaskID: deletedTask.ID, Problem: "deleted problem"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE tasks SET deleted_at=now() WHERE id=$1`, deletedTask.ID); err != nil {
		t.Fatal(err)
	}
	// Deterministic ordering: the approved row is newer than the draft row.
	if _, err := pg.Exec(`UPDATE specs SET updated_at = now() - interval '1 minute' WHERE task_id=$1`, draftTask.ID); err != nil {
		t.Fatal(err)
	}

	s := specsListTestServer(pg)
	list := func(target string) []db.SpecListItem {
		t.Helper()
		rec := httptest.NewRecorder()
		s.listSpecs(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s", target, rec.Code, rec.Body.String())
		}
		var body struct {
			Specs []db.SpecListItem `json:"specs"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: decode: %v", target, err)
		}
		if body.Specs == nil {
			t.Fatalf("%s: specs is null, want array", target)
		}
		return body.Specs
	}
	index := func(items []db.SpecListItem) map[int64]int {
		out := make(map[int64]int, len(items))
		for i, item := range items {
			out[item.TaskID] = i
		}
		return out
	}

	all := list("/api/specs?limit=200")
	pos := index(all)
	draft, ok := pos[draftTask.ID]
	if !ok {
		t.Fatalf("draft spec of task %d missing from list", draftTask.ID)
	}
	approved, ok := pos[approvedTask.ID]
	if !ok {
		t.Fatalf("approved spec of task %d missing from list", approvedTask.ID)
	}
	if approved >= draft {
		t.Fatalf("ordering: approved index %d not before draft index %d", approved, draft)
	}
	if _, ok := pos[deletedTask.ID]; ok {
		t.Fatalf("spec of soft-deleted task %d must not be listed", deletedTask.ID)
	}
	for _, item := range all {
		if item.TaskID != draftTask.ID {
			continue
		}
		if item.TaskName != draftTask.Name {
			t.Fatalf("draft task name = %q, want %q", item.TaskName, draftTask.Name)
		}
		if item.Domain != "code" || item.Status != "draft" || item.Problem != "the draft problem" || item.Scope != "the draft scope" {
			t.Fatalf("draft item = %+v", item)
		}
		if item.Criteria != 2 {
			t.Fatalf("draft criteria = %d, want 2", item.Criteria)
		}
		if len(item.TouchList) != 2 || item.TouchList[0] != "db/verification.go" || item.TouchList[1] != "server/specs_list.go" {
			t.Fatalf("draft touch list = %v", item.TouchList)
		}
		if item.ApprovedAt != nil {
			t.Fatalf("draft approved_at = %v, want nil", item.ApprovedAt)
		}
		if item.UpdatedAt.IsZero() {
			t.Fatal("draft updated_at is zero")
		}
	}
	for _, item := range all {
		if item.TaskID != approvedTask.ID {
			continue
		}
		if item.Status != "approved" || item.Criteria != 1 {
			t.Fatalf("approved item = %+v", item)
		}
		if approvedSpec.ApprovedAt == nil || item.ApprovedAt == nil {
			t.Fatalf("approved at missing: %+v", item)
		}
		if item.Problem != "the approved problem" {
			t.Fatalf("approved problem = %q", item.Problem)
		}
	}
	fallback := fmt.Sprintf("specs-list-fallback-%d", stamp)
	unnamedFound := false
	for _, item := range all {
		if item.TaskID == unnamedTask.ID {
			unnamedFound = true
			if item.TaskName != fallback {
				t.Fatalf("unnamed task name = %q, want description %q", item.TaskName, fallback)
			}
		}
	}
	if !unnamedFound {
		t.Fatalf("spec of unnamed task %d missing from list", unnamedTask.ID)
	}

	for _, item := range list("/api/specs?status=draft") {
		if item.Status != "draft" {
			t.Fatalf("draft filter returned status %q", item.Status)
		}
		if item.TaskID == approvedTask.ID {
			t.Fatal("draft filter returned the approved spec")
		}
	}
	approvedOnly := list("/api/specs?status=approved")
	approvedPos := index(approvedOnly)
	if _, ok := approvedPos[approvedTask.ID]; !ok {
		t.Fatal("approved filter dropped the approved spec")
	}
	if _, ok := approvedPos[draftTask.ID]; ok {
		t.Fatal("approved filter returned a draft spec")
	}

	if got := list("/api/specs?limit=1"); len(got) != 1 {
		t.Fatalf("limit=1 returned %d rows", len(got))
	}
}
