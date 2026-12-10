package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

// A task row is needed for the FKs. The helper creates an exploration plus a
// paused task and returns its id.
func newVerificationTask(t *testing.T, d *DB) int64 {
	t.Helper()
	ctx := context.Background()
	desc := fmt.Sprintf("verification-test-%d", time.Now().UnixNano())
	var taskID int64
	err := d.QueryRowContext(ctx, `WITH e AS (
  INSERT INTO explorations(description, goal, status) VALUES ($1, 'test', 'open') RETURNING id
)
INSERT INTO tasks(description, goal, exploration_id, status, paused)
SELECT $1, 'test', id, 'paused', true FROM e RETURNING id`, desc).Scan(&taskID)
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	t.Cleanup(func() { _, _ = d.ExecContext(context.Background(), `DELETE FROM tasks WHERE id=$1`, taskID) })
	return taskID
}

func TestVerificationSpecAndRunsCRUD(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	ctx := context.Background()
	taskID := newVerificationTask(t, d)

	// Domain defaults to pentest and can be set only to a known pack.
	if domain, err := d.TaskDomain(ctx, taskID); err != nil || domain != "pentest" {
		t.Fatalf("TaskDomain = %q, %v; want pentest", domain, err)
	}
	if err := d.SetTaskDomain(ctx, taskID, "code"); err != nil {
		t.Fatalf("SetTaskDomain: %v", err)
	}
	if domain, _ := d.TaskDomain(ctx, taskID); domain != "code" {
		t.Fatalf("TaskDomain after set = %q, want code", domain)
	}
	if err := d.SetTaskDomain(ctx, taskID, "bogus"); err == nil {
		t.Fatal("SetTaskDomain accepted an unknown domain")
	}

	// Draft spec, update, approve, and refuse edits after approval.
	spec, err := d.UpsertSpec(ctx, NewSpec{
		TaskID:  taskID,
		Problem: "button label is wrong",
		Scope:   "settings page",
		Acceptance: []AcceptanceCriterion{
			{ID: "ac-1", Text: "label reads Save", TestHint: "component test"},
			{ID: "ac-2", Text: "build is green", TestHint: "go build"},
		},
		TouchList: []string{"web/src/app/settings/**"},
		Risks:     "i18n keys",
	})
	if err != nil {
		t.Fatalf("UpsertSpec: %v", err)
	}
	if spec.Status != "draft" || len(spec.Acceptance) != 2 || spec.Acceptance[0].TestHint != "component test" {
		t.Fatalf("spec = %+v", spec)
	}
	if _, err := d.UpsertSpec(ctx, NewSpec{TaskID: taskID, Acceptance: []AcceptanceCriterion{{ID: "", Text: "x"}}}); err == nil {
		t.Fatal("UpsertSpec accepted a criterion without an id")
	}
	approved, err := d.ApproveSpec(ctx, taskID)
	if err != nil || approved.Status != "approved" || approved.ApprovedAt == nil {
		t.Fatalf("ApproveSpec = %+v, %v", approved, err)
	}
	if _, err := d.UpsertSpec(ctx, NewSpec{TaskID: taskID, Problem: "edit"}); !errors.Is(err, ErrSpecApproved) {
		t.Fatalf("UpsertSpec after approval = %v, want ErrSpecApproved", err)
	}
	again, err := d.ApproveSpec(ctx, taskID)
	if err != nil || again.Status != "approved" {
		t.Fatalf("ApproveSpec idempotent = %+v, %v", again, err)
	}

	// Evidence is idempotent per (task, sha, kind).
	meta := json.RawMessage(`{"kind":"unit"}`)
	ev, err := d.CreateVerificationEvidence(ctx, NewVerificationEvidence{
		TaskID: taskID, Kind: "check_log", SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Size: 12, MediaType: "text/plain", Meta: meta,
	})
	if err != nil {
		t.Fatalf("CreateVerificationEvidence: %v", err)
	}
	ev2, err := d.CreateVerificationEvidence(ctx, NewVerificationEvidence{
		TaskID: taskID, Kind: "check_log", SHA256: ev.SHA256, Size: 12, MediaType: "text/plain", Meta: meta,
	})
	if err != nil || ev2.ID != ev.ID {
		t.Fatalf("evidence idempotency = %+v, %v", ev2, err)
	}

	// Runs, criterion assignment scoped to the task, and listing order.
	status := "pass"
	exit := 0
	run, err := d.CreateVerificationRun(ctx, NewVerificationRun{
		TaskID: taskID, Kind: "unit", Target: "web", Command: "pnpm test", Status: status,
		ExitCode: &exit, DurationMS: 1200, Summary: json.RawMessage(`{"failed":0}`), EvidenceID: &ev.ID, HeadSHA: "abc",
	})
	if err != nil {
		t.Fatalf("CreateVerificationRun: %v", err)
	}
	otherTask := newVerificationTask(t, d)
	if _, err := d.CreateVerificationRun(ctx, NewVerificationRun{TaskID: otherTask, Kind: "build", Status: "pass"}); err != nil {
		t.Fatalf("create other run: %v", err)
	}
	assigned, err := d.AssignVerificationCriterion(ctx, taskID, []int64{run.ID}, "ac-1")
	if err != nil || assigned != 1 {
		t.Fatalf("AssignVerificationCriterion = %d, %v", assigned, err)
	}
	runs, err := d.ListVerificationRuns(ctx, taskID)
	if err != nil || len(runs) != 1 || runs[0].CriterionID != "ac-1" || runs[0].EvidenceID == nil {
		t.Fatalf("ListVerificationRuns = %+v, %v", runs, err)
	}
	if _, err := d.VerificationEvidenceByID(ctx, ev.ID); err != nil {
		t.Fatalf("VerificationEvidenceByID: %v", err)
	}
}
