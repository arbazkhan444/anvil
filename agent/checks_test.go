package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/arbaz-wft/anvil/db"
	"github.com/arbaz-wft/anvil/evidence"
	"github.com/arbaz-wft/anvil/sandbox"
)

// --- pure helpers ---

func TestChecksCommandSelection(t *testing.T) {
	commands := map[string]string{
		"build": "go build ./...",
		"unit":  "go test ./...",
		"lint":  "  ", // blank is not a configured command
		"e2e":   "make e2e",
	}

	cases := []struct {
		name      string
		requested []string
		want      []string
	}{
		{"default runs every configured kind in canonical order", nil, []string{"build", "unit", "e2e"}},
		{"explicit kinds keep request order", []string{"e2e", "build"}, []string{"e2e", "build"}},
		{"duplicates and blanks collapse", []string{"unit", " ", "unit"}, []string{"unit"}},
		{"case and whitespace normalize", []string{" Build "}, []string{"build"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveCheckKinds(tc.requested, commands)
			if err != nil {
				t.Fatalf("resolveCheckKinds(%v): %v", tc.requested, err)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("resolveCheckKinds(%v) = %v, want %v", tc.requested, got, tc.want)
			}
		})
	}

	if _, err := resolveCheckKinds([]string{"smoke"}, commands); err == nil || !strings.Contains(err.Error(), "unknown check kind") {
		t.Fatalf("unknown kind error = %v, want a refusal naming the kind", err)
	}
	if _, err := resolveCheckKinds([]string{"manual"}, commands); err == nil || !strings.Contains(err.Error(), "human attestation") {
		t.Fatalf("manual kind error = %v, want a refusal explaining it is not runnable", err)
	}
	if _, err := resolveCheckKinds([]string{"  "}, commands); err == nil {
		t.Fatal("blank-only kinds were accepted")
	}

	// A configured "test" command is the unit-test command; no other kind is
	// inferred from it.
	legacy := map[string]string{"test": "go test ./..."}
	if cmd, ok := checkCommand(legacy, "unit"); !ok || cmd != "go test ./..." {
		t.Fatalf("checkCommand(test → unit) = %q, %v", cmd, ok)
	}
	if _, ok := checkCommand(legacy, "integration"); ok {
		t.Fatal("a test command must not be invented for integration")
	}
	if _, ok := checkCommand(commands, "lint"); ok {
		t.Fatal("a blank command counts as configured")
	}
	defaults, err := resolveCheckKinds(nil, legacy)
	if err != nil || strings.Join(defaults, ",") != "unit" {
		t.Fatalf("default kinds for a test-only repo = %v, %v; want [unit]", defaults, err)
	}
}

func TestChecksStatusMapping(t *testing.T) {
	cases := []struct {
		name string
		resp sandbox.ExecResponse
		err  error
		want string
	}{
		{"exit zero is pass", sandbox.ExecResponse{ExitCode: 0}, nil, "pass"},
		{"non-zero exit is fail", sandbox.ExecResponse{ExitCode: 1}, nil, "fail"},
		{"timeout is error even with exit zero", sandbox.ExecResponse{ExitCode: 0, TimedOut: true}, nil, "error"},
		{"transport failure is error", sandbox.ExecResponse{}, errors.New("runner gone"), "error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := checkStatus(tc.resp, tc.err); got != tc.want {
				t.Fatalf("checkStatus = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestChecksParseJUnit(t *testing.T) {
	const multi = `go test: running
<testsuites>
  <testsuite name="pkg/a" tests="3" failures="1" errors="0" skipped="1">
    <testcase classname="a" name="TestOK"/>
    <testcase classname="a" name="TestFail"><failure message="boom"/></testcase>
    <testcase classname="a" name="TestSkip"><skipped/></testcase>
  </testsuite>
  <testsuite name="pkg/b" tests="2" failures="0" errors="1" skipped="0">
    <testcase classname="b" name="TestError"><error message="kaput"/></testcase>
    <testcase classname="b" name="TestPass"/>
  </testsuite>
</testsuites>
--- done ---`
	sum, ok := parseJUnit([]byte(multi))
	if !ok {
		t.Fatal("multi-suite report was not parsed")
	}
	if sum.Tests != 5 || sum.Failures != 1 || sum.Errors != 1 || sum.Skipped != 1 {
		t.Fatalf("counts = %+v, want 5 tests / 1 failure / 1 error / 1 skip", sum)
	}
	if strings.Join(sum.FailedTests, ",") != "a.TestFail,b.TestError" {
		t.Fatalf("failed tests = %v", sum.FailedTests)
	}

	// A single <testsuite> root (no <testsuites> wrapper) parses too.
	const single = `<testsuite name="one" tests="1" failures="0"><testcase classname="p" name="TestOne"/></testsuite>`
	sum, ok = parseJUnit([]byte(single))
	if !ok || sum.Tests != 1 || sum.Failures != 0 {
		t.Fatalf("single suite = %+v, %v", sum, ok)
	}

	if _, ok := parseJUnit([]byte("no xml here\nall good")); ok {
		t.Fatal("plain output was reported as a JUnit report")
	}
}

// --- Postgres-backed tool tests ---

func checksTestRepo(t *testing.T, d *db.DB, cmds map[string]string) *db.Repo {
	t.Helper()
	raw, err := json.Marshal(cmds)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("checks-repo-%d", time.Now().UnixNano())
	repo, err := d.CreateRepo(context.Background(), db.NewRepo{
		Name:      name,
		HostPath:  "/tmp/" + name,
		CheckCmds: raw,
	})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	t.Cleanup(func() { _, _ = d.DeleteRepo(context.Background(), repo.ID) })
	return repo
}

func checksTestTask(t *testing.T, d *db.DB, repo *db.Repo, head string) *db.Task {
	t.Helper()
	task, err := d.CreateTaskWithOptions("checks task", "run configured checks", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	if repo != nil {
		taskID := strconv.FormatInt(task.ID, 10)
		if _, err := d.CreateCheckout(context.Background(), db.NewCheckout{
			RepoID:  repo.ID,
			TaskID:  taskID,
			Path:    "/tmp/tasks/" + taskID,
			Branch:  "anvil/" + taskID,
			BaseSHA: head,
			HeadSHA: head,
		}); err != nil {
			t.Fatalf("CreateCheckout: %v", err)
		}
	}
	return task
}

func TestChecksRunAndRecordPG(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	ctx := context.Background()

	// No checkout: the tool refuses instead of guessing a workspace.
	repo := checksTestRepo(t, d, map[string]string{"build": "go build ./...", "test": "go test ./..."})
	noCheckout := checksTestTask(t, d, nil, "")
	ts := NewToolSet(d.Exploration(noCheckout.ExplorationID), "worker")
	ts.SetTaskID(noCheckout.ID)
	ts.SetDB(d)
	res := callGuardTool(t, ts.runChecksTool(), `{"kinds":["build"]}`)
	if !res.IsError || !strings.Contains(res.Flatten(), "no checkout") {
		t.Fatalf("no-checkout refusal = %v %q", res.IsError, res.Flatten())
	}

	// No configured commands: refuse, never invent one.
	emptyRepo := checksTestRepo(t, d, nil)
	noCmds := checksTestTask(t, d, emptyRepo, "abc123")
	ts = NewToolSet(d.Exploration(noCmds.ExplorationID), "worker")
	ts.SetTaskID(noCmds.ID)
	ts.SetDB(d)
	res = callGuardTool(t, ts.runChecksTool(), `{}`)
	if !res.IsError || !strings.Contains(res.Flatten(), "no check commands") {
		t.Fatalf("no-command refusal = %v %q", res.IsError, res.Flatten())
	}

	// Configured checks: with no sandbox in this test the transport fails, which
	// must record error runs (never pass) with their log as evidence.
	task := checksTestTask(t, d, repo, "abc123")
	ev := evidence.New(d, nil, t.TempDir())
	ts = NewToolSet(d.Exploration(task.ExplorationID), "worker")
	ts.SetTaskID(task.ID)
	ts.SetDB(d)
	ts.SetEvidenceStore(ev)
	// "unit" resolves the repo's "test" command.
	res = callGuardTool(t, ts.runChecksTool(), `{"kinds":["build","unit"],"target":"pkg/x","timeout_ms":5000}`)
	if res.IsError {
		t.Fatalf("run_checks: %s", res.Flatten())
	}
	var out checksOut
	if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil {
		t.Fatalf("parse run_checks: %v (%s)", err, res.Flatten())
	}
	if len(out.Runs) != 2 {
		t.Fatalf("runs = %+v, want build and unit", out.Runs)
	}
	for _, r := range out.Runs {
		if r.ID <= 0 || r.Status != "error" || r.EvidenceID == nil || r.ExitCode != nil {
			t.Fatalf("run = %+v, want an error run with an evidence id and no exit code", r)
		}
	}
	if strings.Join(out.Failed, ",") != "build,unit" {
		t.Fatalf("failed = %v", out.Failed)
	}

	// A requested kind with no configured command is reported as skipped with a
	// reason and records no run — run_checks never invents a command.
	res = callGuardTool(t, ts.runChecksTool(), `{"kinds":["lint"]}`)
	if res.IsError {
		t.Fatalf("skipped kind: %s", res.Flatten())
	}
	var skipped checksOut
	if err := json.Unmarshal([]byte(res.Flatten()), &skipped); err != nil {
		t.Fatalf("parse skipped kind: %v (%s)", err, res.Flatten())
	}
	if len(skipped.Runs) != 1 || skipped.Runs[0].Kind != "lint" || skipped.Runs[0].Status != "skipped" ||
		skipped.Runs[0].Reason == "" || skipped.Runs[0].ID != 0 || len(skipped.Failed) != 0 {
		t.Fatalf("skipped kind = %+v (failed %v)", skipped.Runs, skipped.Failed)
	}

	runs, err := d.ListVerificationRuns(ctx, task.ID)
	if err != nil || len(runs) != 2 {
		t.Fatalf("stored runs = %d, %v; want 2", len(runs), err)
	}
	for _, r := range runs {
		if r.HeadSHA != "abc123" || r.Target != "pkg/x" || r.CriterionID != "" {
			t.Fatalf("stored run = %+v, want head abc123, target pkg/x, unassigned", r)
		}
		var summary struct {
			ExitCode   *int     `json:"exit_code"`
			TimedOut   bool     `json:"timed_out"`
			OutputByte int      `json:"output_bytes"`
			Failed     []string `json:"failed_tests"`
		}
		if err := json.Unmarshal(r.Summary, &summary); err != nil || summary.OutputByte == 0 || summary.ExitCode != nil {
			t.Fatalf("summary %s = %+v, %v", r.Summary, summary, err)
		}
		row, err := d.VerificationEvidenceByID(ctx, *r.EvidenceID)
		if err != nil || row == nil || row.Kind != "check_log" || row.MediaType != "text/plain" || row.SHA256 == "" || row.Size == 0 {
			t.Fatalf("evidence row = %+v, %v", row, err)
		}
		blob, err := os.ReadFile(filepath.Join(ev.Dir, "blobs", row.SHA256[:2], row.SHA256+".bin"))
		if err != nil || !strings.Contains(string(blob), "sandbox") {
			t.Fatalf("evidence blob = %q, %v", blob, err)
		}
	}

	// record_verification needs an approved spec with the criterion.
	spec, err := d.UpsertSpec(ctx, db.NewSpec{
		TaskID:     task.ID,
		Problem:    "ship the fix",
		Acceptance: []db.AcceptanceCriterion{{ID: "ac-1", Text: "build and tests run"}},
	})
	if err != nil || spec == nil {
		t.Fatalf("UpsertSpec: %v", err)
	}
	if _, err := d.ApproveSpec(ctx, task.ID); err != nil {
		t.Fatalf("ApproveSpec: %v", err)
	}
	runIDs := []int64{runs[0].ID, runs[1].ID}
	payload, _ := json.Marshal(map[string]any{"criterion_id": "ac-1", "run_ids": runIDs, "note": "ran the configured checks"})
	res = callGuardTool(t, ts.recordVerificationTool(), string(payload))
	if res.IsError {
		t.Fatalf("record_verification: %s", res.Flatten())
	}
	var rec struct {
		CriterionID string `json:"criterion_id"`
		Assigned    int    `json:"assigned"`
		Note        string `json:"note"`
	}
	if err := json.Unmarshal([]byte(res.Flatten()), &rec); err != nil || rec.CriterionID != "ac-1" || rec.Assigned != 2 || rec.Note == "" {
		t.Fatalf("record_verification = %+v, %v (%s)", rec, err, res.Flatten())
	}
	stored, _ := d.ListVerificationRuns(ctx, task.ID)
	for _, r := range stored {
		if r.CriterionID != "ac-1" {
			t.Fatalf("run %d criterion = %q, want ac-1", r.ID, r.CriterionID)
		}
	}

	// A criterion outside the approved spec is refused.
	res = callGuardTool(t, ts.recordVerificationTool(), `{"criterion_id":"ac-404","run_ids":[`+strconv.FormatInt(runIDs[0], 10)+`]}`)
	if !res.IsError || !strings.Contains(res.Flatten(), "does not exist") {
		t.Fatalf("unknown criterion = %v %q", res.IsError, res.Flatten())
	}

	// A run from another task is refused.
	foreign := checksTestTask(t, d, nil, "")
	foreignRun, err := d.CreateVerificationRun(ctx, db.NewVerificationRun{TaskID: foreign.ID, Kind: "build", Status: "pass"})
	if err != nil {
		t.Fatalf("CreateVerificationRun(foreign): %v", err)
	}
	res = callGuardTool(t, ts.recordVerificationTool(), `{"criterion_id":"ac-1","run_ids":[`+strconv.FormatInt(foreignRun.ID, 10)+`]}`)
	if !res.IsError || !strings.Contains(res.Flatten(), "does not belong") {
		t.Fatalf("foreign run = %v %q", res.IsError, res.Flatten())
	}

	// A draft spec is not a verification contract.
	draft := checksTestTask(t, d, nil, "")
	if _, err := d.UpsertSpec(ctx, db.NewSpec{TaskID: draft.ID, Acceptance: []db.AcceptanceCriterion{{ID: "ac-1", Text: "x"}}}); err != nil {
		t.Fatalf("UpsertSpec(draft): %v", err)
	}
	tsDraft := NewToolSet(d.Exploration(draft.ExplorationID), "worker")
	tsDraft.SetTaskID(draft.ID)
	tsDraft.SetDB(d)
	res = callGuardTool(t, tsDraft.recordVerificationTool(), `{"criterion_id":"ac-1"}`)
	if !res.IsError || !strings.Contains(res.Flatten(), "not approved") {
		t.Fatalf("draft spec = %v %q", res.IsError, res.Flatten())
	}
}

// TestChecksRecordVerificationCriteriaPG covers the criterion fallback: a
// worker that names no criterion inherits its owning intent's criterion_ids.
func TestChecksRecordVerificationCriteriaPG(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	ctx := context.Background()

	t.Run("single criterion from the owning intent", func(t *testing.T) {
		task, store := recordCriteriaTask(t, d, "ac-1")
		run := recordCriteriaRun(t, d, task.ID)
		intent := addGuardNode(t, store, db.KindIntent, map[string]any{
			"summary":       "make the failing test pass",
			"criterion_ids": []string{"ac-1"},
		}, "running")
		ts := NewToolSet(store, "worker")
		ts.SetTaskID(task.ID)
		ts.SetDB(d)
		ts.SetOwnerNode(intent)

		res := callGuardTool(t, ts.recordVerificationTool(), fmt.Sprintf(`{"run_ids":[%d]}`, run.ID))
		if res.IsError {
			t.Fatalf("inherited criterion: %s", res.Flatten())
		}
		var out struct {
			CriterionID  string   `json:"criterion_id"`
			CriterionIDs []string `json:"criterion_ids"`
			Assigned     int      `json:"assigned"`
		}
		if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil {
			t.Fatalf("parse result: %v (%s)", err, res.Flatten())
		}
		if out.CriterionID != "ac-1" || strings.Join(out.CriterionIDs, ",") != "ac-1" || out.Assigned != 1 {
			t.Fatalf("result = %+v, want ac-1 assigned once", out)
		}
		runs, err := d.ListVerificationRuns(ctx, task.ID)
		if err != nil || len(runs) != 1 || runs[0].CriterionID != "ac-1" {
			t.Fatalf("stored runs = %+v, %v; want the run linked to ac-1", runs, err)
		}
	})

	t.Run("several intent criteria link the runs to each", func(t *testing.T) {
		task, store := recordCriteriaTask(t, d, "ac-1", "ac-2")
		run := recordCriteriaRun(t, d, task.ID)
		intent := addGuardNode(t, store, db.KindIntent, map[string]any{
			"summary":       "one handler test covers both criteria",
			"criterion_ids": []string{"ac-1", "ac-2"},
		}, "running")
		ts := NewToolSet(store, "worker")
		ts.SetTaskID(task.ID)
		ts.SetDB(d)
		ts.SetOwnerNode(intent)

		// Every id is validated against the spec before anything is linked.
		res := callGuardTool(t, ts.recordVerificationTool(), fmt.Sprintf(`{"criterion_ids":["ac-1","ac-404"],"run_ids":[%d]}`, run.ID))
		if !res.IsError || !strings.Contains(res.Flatten(), "ac-404") {
			t.Fatalf("unknown criterion = %v %q", res.IsError, res.Flatten())
		}
		if runs, _ := d.ListVerificationRuns(ctx, task.ID); len(runs) != 1 || runs[0].CriterionID != "" {
			t.Fatalf("a refused id still linked a run: %+v", runs)
		}

		// With no explicit argument the intent's criteria drive the assignment.
		res = callGuardTool(t, ts.recordVerificationTool(), fmt.Sprintf(`{"run_ids":[%d],"note":"covers both"}`, run.ID))
		if res.IsError {
			t.Fatalf("multi criterion: %s", res.Flatten())
		}
		var out struct {
			CriterionID  string   `json:"criterion_id"`
			CriterionIDs []string `json:"criterion_ids"`
			Assigned     int      `json:"assigned"`
			Note         string   `json:"note"`
		}
		if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil {
			t.Fatalf("parse result: %v (%s)", err, res.Flatten())
		}
		if out.CriterionID != "" || strings.Join(out.CriterionIDs, ",") != "ac-1,ac-2" || out.Assigned != 2 || out.Note != "covers both" {
			t.Fatalf("result = %+v, want both criteria assigned", out)
		}
		runs, err := d.ListVerificationRuns(ctx, task.ID)
		if err != nil || len(runs) != 2 {
			t.Fatalf("stored runs = %+v, %v; want one run per criterion", runs, err)
		}
		byCriterion := map[string]db.VerificationRun{}
		for _, r := range runs {
			byCriterion[r.CriterionID] = r
		}
		for _, id := range []string{"ac-1", "ac-2"} {
			r, ok := byCriterion[id]
			if !ok || r.Status != "pass" || r.Kind != "unit" || r.HeadSHA != run.HeadSHA ||
				r.Command != run.Command || r.DurationMS != run.DurationMS {
				t.Fatalf("criterion %s = %+v (all: %+v)", id, r, runs)
			}
		}

		// Repeating the call adds no rows (already linked or equivalent).
		res = callGuardTool(t, ts.recordVerificationTool(), fmt.Sprintf(`{"run_ids":[%d]}`, run.ID))
		if res.IsError {
			t.Fatalf("repeat: %s", res.Flatten())
		}
		if again, _ := d.ListVerificationRuns(ctx, task.ID); len(again) != 2 {
			t.Fatalf("repeat created rows: %+v", again)
		}
	})

	t.Run("explicit criterion_ids override the intent", func(t *testing.T) {
		task, store := recordCriteriaTask(t, d, "ac-1", "ac-2")
		run := recordCriteriaRun(t, d, task.ID)
		intent := addGuardNode(t, store, db.KindIntent, map[string]any{
			"summary":       "intent names ac-1",
			"criterion_ids": []string{"ac-1"},
		}, "running")
		ts := NewToolSet(store, "worker")
		ts.SetTaskID(task.ID)
		ts.SetDB(d)
		ts.SetOwnerNode(intent)

		res := callGuardTool(t, ts.recordVerificationTool(), fmt.Sprintf(`{"criterion_ids":["ac-2"],"run_ids":[%d]}`, run.ID))
		if res.IsError {
			t.Fatalf("explicit criterion_ids: %s", res.Flatten())
		}
		runs, err := d.ListVerificationRuns(ctx, task.ID)
		if err != nil || len(runs) != 1 || runs[0].CriterionID != "ac-2" {
			t.Fatalf("stored runs = %+v, %v; want only ac-2", runs, err)
		}
	})

	t.Run("no criterion is refused", func(t *testing.T) {
		task, store := recordCriteriaTask(t, d, "ac-1")
		run := recordCriteriaRun(t, d, task.ID)
		intent := addGuardNode(t, store, db.KindIntent, map[string]any{"summary": "no criteria named"}, "running")
		ts := NewToolSet(store, "worker")
		ts.SetTaskID(task.ID)
		ts.SetDB(d)
		ts.SetOwnerNode(intent)

		res := callGuardTool(t, ts.recordVerificationTool(), fmt.Sprintf(`{"run_ids":[%d]}`, run.ID))
		if !res.IsError || !strings.Contains(res.Flatten(), "criterion_id is required") {
			t.Fatalf("intent without criteria = %v %q", res.IsError, res.Flatten())
		}
		// No owning intent at all is the same refusal.
		ts.SetOwnerNode(0)
		res = callGuardTool(t, ts.recordVerificationTool(), fmt.Sprintf(`{"run_ids":[%d]}`, run.ID))
		if !res.IsError || !strings.Contains(res.Flatten(), "criterion_id is required") {
			t.Fatalf("no owning intent = %v %q", res.IsError, res.Flatten())
		}
	})
}

func recordCriteriaTask(t *testing.T, d *db.DB, ids ...string) (*db.Task, *db.ExplorationStore) {
	t.Helper()
	task := checksTestTask(t, d, nil, "")
	spec := db.NewSpec{TaskID: task.ID, Problem: "record criteria"}
	for _, id := range ids {
		spec.Acceptance = append(spec.Acceptance, db.AcceptanceCriterion{ID: id, Text: "verify " + id})
	}
	if _, err := d.UpsertSpec(context.Background(), spec); err != nil {
		t.Fatalf("UpsertSpec: %v", err)
	}
	if _, err := d.ApproveSpec(context.Background(), task.ID); err != nil {
		t.Fatalf("ApproveSpec: %v", err)
	}
	return task, d.Exploration(task.ExplorationID)
}

func recordCriteriaRun(t *testing.T, d *db.DB, taskID int64) db.VerificationRun {
	t.Helper()
	exit := 0
	run, err := d.CreateVerificationRun(context.Background(), db.NewVerificationRun{
		TaskID:     taskID,
		Kind:       "unit",
		Target:     "pkg/record",
		Command:    "go test ./pkg/record",
		Status:     "pass",
		ExitCode:   &exit,
		DurationMS: 1200,
		Summary:    json.RawMessage(`{"failed_tests":[]}`),
		HeadSHA:    "feed1234",
	})
	if err != nil {
		t.Fatalf("CreateVerificationRun: %v", err)
	}
	return *run
}

func TestChecksProveGoalDomainSeamPG(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	ctx := context.Background()

	// Code task: an unverified fact closes the goal only through the code gate.
	codeRepo := checksTestRepo(t, d, map[string]string{"unit": "go test ./..."})
	codeTask := checksTestTask(t, d, codeRepo, "cafe1234")
	if err := d.SetTaskDomain(ctx, codeTask.ID, "code"); err != nil {
		t.Fatalf("SetTaskDomain: %v", err)
	}
	if _, err := d.UpsertSpec(ctx, db.NewSpec{
		TaskID:     codeTask.ID,
		Problem:    "make the test pass",
		Acceptance: []db.AcceptanceCriterion{{ID: "ac-1", Text: "unit test passes"}},
	}); err != nil {
		t.Fatalf("UpsertSpec: %v", err)
	}
	if _, err := d.ApproveSpec(ctx, codeTask.ID); err != nil {
		t.Fatalf("ApproveSpec: %v", err)
	}
	store := d.Exploration(codeTask.ExplorationID)
	goal := addGuardNode(t, store, db.KindGoal, map[string]any{"text": "make the test pass"}, "open")
	evNode := addGuardNode(t, store, db.KindFact, map[string]any{"text": "checks are green"}, "confirmed")
	ts := NewToolSet(store, "planner")
	ts.SetTaskID(codeTask.ID)
	ts.SetDB(d)
	prove := func() (bool, string) {
		in, _ := json.Marshal(map[string]any{"goal_id": goal, "evidence_id": evNode, "reason": "verified"})
		res := callGuardTool(t, ts.proveGoal(), string(in))
		return res.IsError, res.Flatten()
	}

	// No run yet: refused, goal stays open.
	if isErr, msg := prove(); !isErr || !strings.Contains(msg, "code proof gate") || nodeState(t, store, goal) != "open" || ts.GoalMet {
		t.Fatalf("no-run code proof = isErr=%v state=%q msg=%q", isErr, nodeState(t, store, goal), msg)
	}

	// A passing unit run against the checkout head satisfies the gate, even
	// though the evidence fact has no pentest provenance (it would be refused on
	// a pentest task).
	if _, err := d.CreateVerificationRun(ctx, db.NewVerificationRun{
		TaskID:      codeTask.ID,
		CriterionID: "ac-1",
		Kind:        "unit",
		Status:      "pass",
		HeadSHA:     "cafe1234",
	}); err != nil {
		t.Fatalf("CreateVerificationRun: %v", err)
	}
	if isErr, msg := prove(); isErr || nodeState(t, store, goal) != "met" || !ts.GoalMet {
		t.Fatalf("code proof = isErr=%v state=%q GoalMet=%v msg=%q", isErr, nodeState(t, store, goal), ts.GoalMet, msg)
	}

	// Pentest task with the same shape: the branch must not engage, so the
	// unverified fact is refused by the existing rules and the goal stays open.
	penTask := checksTestTask(t, d, nil, "")
	penStore := d.Exploration(penTask.ExplorationID)
	penGoal := addGuardNode(t, penStore, db.KindGoal, map[string]any{"text": "prove the target"}, "open")
	penEv := addGuardNode(t, penStore, db.KindFact, map[string]any{"text": "unverified observation"}, "confirmed")
	penTS := NewToolSet(penStore, "planner")
	penTS.SetTaskID(penTask.ID)
	penTS.SetDB(d)
	in, _ := json.Marshal(map[string]any{"goal_id": penGoal, "evidence_id": penEv, "reason": "looks done"})
	res := callGuardTool(t, penTS.proveGoal(), string(in))
	if !res.IsError || nodeState(t, penStore, penGoal) != "open" || penTS.GoalMet {
		t.Fatalf("pentest rules changed: isErr=%v state=%q msg=%q", res.IsError, nodeState(t, penStore, penGoal), res.Flatten())
	}
	if strings.Contains(res.Flatten(), "code proof gate") {
		t.Fatalf("pentest task took the code branch: %q", res.Flatten())
	}
}
