package db

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// newCodeStatsTask creates a task in the given domain and lifecycle status
// without going through the planner. Cleanup hard-deletes it, which cascades
// to its spec and verification runs.
func newCodeStatsTask(t *testing.T, d *DB, domain, status string) int64 {
	t.Helper()
	ctx := context.Background()
	desc := fmt.Sprintf("code-stats-test-%s-%d", status, time.Now().UnixNano())
	var taskID int64
	err := d.QueryRowContext(ctx, `WITH e AS (
  INSERT INTO explorations(description, goal, status) VALUES ($1, 'code stats', 'open') RETURNING id
)
INSERT INTO tasks(description, goal, exploration_id, status, paused, domain)
SELECT $1, 'code stats', id, $2, false, $3 FROM e RETURNING id`, desc, status, domain).Scan(&taskID)
	if err != nil {
		t.Fatalf("create %s/%s task: %v", domain, status, err)
	}
	t.Cleanup(func() { _, _ = d.ExecContext(context.Background(), `DELETE FROM tasks WHERE id=$1`, taskID) })
	return taskID
}

func TestCodeStats(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	ctx := context.Background()

	// Other tests share this database; assert on the delta this test adds.
	before, err := d.CodeStats(ctx)
	if err != nil {
		t.Fatalf("CodeStats before: %v", err)
	}

	openTask := newCodeStatsTask(t, d, "code", "created")
	draftTask := newCodeStatsTask(t, d, "code", "running")
	approvedTask := newCodeStatsTask(t, d, "code", "paused")
	doneTask := newCodeStatsTask(t, d, "code", "done")
	pentestTask := newCodeStatsTask(t, d, "pentest", "created")
	deletedTask := newCodeStatsTask(t, d, "code", "created")

	if _, err := d.UpsertSpec(ctx, NewSpec{TaskID: draftTask, Problem: "draft spec"}); err != nil {
		t.Fatalf("UpsertSpec draft: %v", err)
	}
	if _, err := d.UpsertSpec(ctx, NewSpec{TaskID: approvedTask, Problem: "approved spec"}); err != nil {
		t.Fatalf("UpsertSpec approved: %v", err)
	}
	if _, err := d.ApproveSpec(ctx, approvedTask); err != nil {
		t.Fatalf("ApproveSpec: %v", err)
	}
	// A finished but live code task still contributes its spec: "live" is about
	// deletion, not lifecycle status.
	if _, err := d.UpsertSpec(ctx, NewSpec{TaskID: doneTask, Problem: "finished spec"}); err != nil {
		t.Fatalf("UpsertSpec done: %v", err)
	}
	if _, err := d.ApproveSpec(ctx, doneTask); err != nil {
		t.Fatalf("ApproveSpec done: %v", err)
	}
	// A pentest task and a soft-deleted code task must not leak into any count.
	if _, err := d.UpsertSpec(ctx, NewSpec{TaskID: pentestTask, Problem: "pentest spec"}); err != nil {
		t.Fatalf("UpsertSpec pentest: %v", err)
	}
	if _, err := d.UpsertSpec(ctx, NewSpec{TaskID: deletedTask, Problem: "deleted spec"}); err != nil {
		t.Fatalf("UpsertSpec deleted: %v", err)
	}

	runs := []struct {
		taskID int64
		status string
	}{
		{openTask, "pass"},
		{openTask, "pass"},
		{openTask, "fail"},
		{openTask, "error"},
		{openTask, "skipped"},
		{doneTask, "pass"},
		{pentestTask, "pass"},
		{deletedTask, "fail"},
	}
	for i, run := range runs {
		if _, err := d.CreateVerificationRun(ctx, NewVerificationRun{
			TaskID:      run.taskID,
			CriterionID: fmt.Sprintf("ac-%d", i),
			Kind:        "unit",
			Command:     "go test ./...",
			Status:      run.status,
		}); err != nil {
			t.Fatalf("CreateVerificationRun(%s): %v", run.status, err)
		}
	}

	if _, err := d.ExecContext(ctx, `UPDATE tasks SET deleted_at=now() WHERE id=$1`, deletedTask); err != nil {
		t.Fatalf("soft-delete task: %v", err)
	}

	stamp := time.Now().UnixNano()
	repoDone, err := d.CreateRepo(ctx, NewRepo{Name: fmt.Sprintf("code-stats-done-%d", stamp), HostPath: "/tmp/code-stats-done"})
	if err != nil {
		t.Fatalf("CreateRepo done: %v", err)
	}
	t.Cleanup(func() { _, _ = d.DeleteRepo(context.Background(), repoDone.ID) })
	repoNew, err := d.CreateRepo(ctx, NewRepo{Name: fmt.Sprintf("code-stats-new-%d", stamp), HostPath: "/tmp/code-stats-new"})
	if err != nil {
		t.Fatalf("CreateRepo new: %v", err)
	}
	t.Cleanup(func() { _, _ = d.DeleteRepo(context.Background(), repoNew.ID) })
	if _, err := d.ExecContext(ctx, `UPDATE repos SET index_status='done' WHERE id=$1`, repoDone.ID); err != nil {
		t.Fatalf("mark repo indexed: %v", err)
	}

	after, err := d.CodeStats(ctx)
	if err != nil {
		t.Fatalf("CodeStats after: %v", err)
	}

	checks := []struct {
		name string
		got  int64
		want int64
	}{
		// created + running + paused are open; done, pentest and deleted are not.
		{"open tasks", after.OpenTasks - before.OpenTasks, 3},
		{"draft specs", after.SpecsDraft - before.SpecsDraft, 1},
		{"approved specs", after.SpecsApproved - before.SpecsApproved, 2},
		// 5 runs on an open task + 1 on a finished but live code task; pentest and deleted are excluded.
		{"checks total", after.ChecksTotal - before.ChecksTotal, 6},
		{"checks pass", after.ChecksPass - before.ChecksPass, 3},
		{"checks fail", after.ChecksFail - before.ChecksFail, 1},
		{"repos total", after.ReposTotal - before.ReposTotal, 2},
		{"repos indexed", after.ReposIndexed - before.ReposIndexed, 1},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s delta = %d, want %d", c.name, c.got, c.want)
		}
	}

	// The API contract is snake_case JSON.
	raw, err := json.Marshal(after)
	if err != nil {
		t.Fatalf("marshal CodeStats: %v", err)
	}
	var fields map[string]int64
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshal CodeStats: %v", err)
	}
	for _, key := range []string{
		"open_tasks", "specs_draft", "specs_approved",
		"checks_total", "checks_pass", "checks_fail",
		"repos_total", "repos_indexed",
	} {
		if _, ok := fields[key]; !ok {
			t.Errorf("CodeStats JSON missing %q: %s", key, raw)
		}
	}
}
