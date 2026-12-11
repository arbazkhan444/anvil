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

func codeStatsTestServer(pg *db.DB) *Server {
	return &Server{m: &Manager{pg: pg}}
}

func TestCodeStatsNoDB(t *testing.T) {
	s := codeStatsTestServer(nil)
	rec := httptest.NewRecorder()
	s.codeStats(rec, httptest.NewRequest(http.MethodGet, "/api/code/stats", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no db: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// PG test: needs a PostgreSQL database (ARTEX_PG_DSN); skipped without one.
func TestCodeStatsPG(t *testing.T) {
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

	// Other tests share this database; assert on the delta this test adds.
	before, err := pg.CodeStats(ctx)
	if err != nil {
		t.Fatalf("CodeStats before: %v", err)
	}

	stamp := time.Now().UnixNano()
	task := func(domain, status string) *db.Task {
		t.Helper()
		tk, err := pg.CreateTaskWithOptions(
			fmt.Sprintf("code-stats-%s-%s-%d", domain, status, stamp),
			"code stats",
			db.TaskCreateOptions{Domain: domain},
		)
		if err != nil {
			t.Fatalf("create %s/%s task: %v", domain, status, err)
		}
		t.Cleanup(func() { _ = pg.DeleteTask(tk.ID) })
		if status != "created" {
			if _, err := pg.ExecContext(ctx, `UPDATE tasks SET status=$1 WHERE id=$2`, status, tk.ID); err != nil {
				t.Fatalf("set task status %s: %v", status, err)
			}
		}
		return tk
	}

	openTask := task("code", "created")
	draftTask := task("code", "running")
	approvedTask := task("code", "paused")
	doneTask := task("code", "done")
	pentestTask := task("pentest", "created")
	deletedTask := task("code", "created")

	if _, err := pg.UpsertSpec(ctx, db.NewSpec{TaskID: draftTask.ID, Problem: "draft spec"}); err != nil {
		t.Fatalf("UpsertSpec draft: %v", err)
	}
	if _, err := pg.UpsertSpec(ctx, db.NewSpec{TaskID: approvedTask.ID, Problem: "approved spec"}); err != nil {
		t.Fatalf("UpsertSpec approved: %v", err)
	}
	if _, err := pg.ApproveSpec(ctx, approvedTask.ID); err != nil {
		t.Fatalf("ApproveSpec: %v", err)
	}
	// A finished but live code task still contributes its spec: "live" is about
	// deletion, not lifecycle status.
	if _, err := pg.UpsertSpec(ctx, db.NewSpec{TaskID: doneTask.ID, Problem: "finished spec"}); err != nil {
		t.Fatalf("UpsertSpec done: %v", err)
	}
	if _, err := pg.ApproveSpec(ctx, doneTask.ID); err != nil {
		t.Fatalf("ApproveSpec done: %v", err)
	}
	if _, err := pg.UpsertSpec(ctx, db.NewSpec{TaskID: pentestTask.ID, Problem: "pentest spec"}); err != nil {
		t.Fatalf("UpsertSpec pentest: %v", err)
	}
	if _, err := pg.UpsertSpec(ctx, db.NewSpec{TaskID: deletedTask.ID, Problem: "deleted spec"}); err != nil {
		t.Fatalf("UpsertSpec deleted: %v", err)
	}

	runs := []struct {
		taskID int64
		status string
	}{
		{openTask.ID, "pass"},
		{openTask.ID, "pass"},
		{openTask.ID, "fail"},
		{openTask.ID, "error"},
		{openTask.ID, "skipped"},
		{doneTask.ID, "pass"},
		{pentestTask.ID, "pass"},
		{deletedTask.ID, "fail"},
	}
	for i, run := range runs {
		if _, err := pg.CreateVerificationRun(ctx, db.NewVerificationRun{
			TaskID:      run.taskID,
			CriterionID: fmt.Sprintf("ac-%d", i),
			Kind:        "unit",
			Command:     "go test ./...",
			Status:      run.status,
		}); err != nil {
			t.Fatalf("CreateVerificationRun(%s): %v", run.status, err)
		}
	}

	if _, err := pg.ExecContext(ctx, `UPDATE tasks SET deleted_at=now() WHERE id=$1`, deletedTask.ID); err != nil {
		t.Fatalf("soft-delete task: %v", err)
	}

	repoDone, err := pg.CreateRepo(ctx, db.NewRepo{
		Name:     fmt.Sprintf("code-stats-done-%d", stamp),
		HostPath: "/tmp/code-stats-done",
	})
	if err != nil {
		t.Fatalf("CreateRepo done: %v", err)
	}
	t.Cleanup(func() { _, _ = pg.DeleteRepo(context.Background(), repoDone.ID) })
	repoNew, err := pg.CreateRepo(ctx, db.NewRepo{
		Name:     fmt.Sprintf("code-stats-new-%d", stamp),
		HostPath: "/tmp/code-stats-new",
	})
	if err != nil {
		t.Fatalf("CreateRepo new: %v", err)
	}
	t.Cleanup(func() { _, _ = pg.DeleteRepo(context.Background(), repoNew.ID) })
	if _, err := pg.ExecContext(ctx, `UPDATE repos SET index_status='done' WHERE id=$1`, repoDone.ID); err != nil {
		t.Fatalf("mark repo indexed: %v", err)
	}

	s := codeStatsTestServer(pg)
	rec := httptest.NewRecorder()
	s.codeStats(rec, httptest.NewRequest(http.MethodGet, "/api/code/stats", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	var got db.CodeStats
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v body=%s", err, rec.Body.String())
	}
	checks := []struct {
		name string
		got  int64
		want int64
	}{
		// created + running + paused are open; done, pentest and deleted are not.
		{"open tasks", got.OpenTasks - before.OpenTasks, 3},
		{"draft specs", got.SpecsDraft - before.SpecsDraft, 1},
		{"approved specs", got.SpecsApproved - before.SpecsApproved, 2},
		// 5 runs on an open task + 1 on a finished but live code task; pentest and deleted are excluded.
		{"checks total", got.ChecksTotal - before.ChecksTotal, 6},
		{"checks pass", got.ChecksPass - before.ChecksPass, 3},
		{"checks fail", got.ChecksFail - before.ChecksFail, 1},
		{"repos total", got.ReposTotal - before.ReposTotal, 2},
		{"repos indexed", got.ReposIndexed - before.ReposIndexed, 1},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s delta = %d, want %d (body=%s)", c.name, c.got, c.want, rec.Body.String())
		}
	}

	// Snake_case keys are the wire contract the panel reads.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &fields); err != nil {
		t.Fatalf("decode field map: %v", err)
	}
	for _, key := range []string{
		"open_tasks", "specs_draft", "specs_approved",
		"checks_total", "checks_pass", "checks_fail",
		"repos_total", "repos_indexed",
	} {
		if _, ok := fields[key]; !ok {
			t.Errorf("response missing %q: %s", key, rec.Body.String())
		}
	}
}
