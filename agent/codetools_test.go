package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
	"github.com/arbaz-wft/anvil/db"
)

func toolNames(tools []actool.CoreTool) map[string]bool {
	out := make(map[string]bool, len(tools))
	for _, t := range tools {
		out[t.Name()] = true
	}
	return out
}

// TestCodePlannerTools pins the code planner allowlist: intent generation and
// goal judgement, and none of the pentest objects.
func TestCodePlannerTools(t *testing.T) {
	ts := NewToolSet(nil, "code_planner")
	got := toolNames(ts.CodePlannerTools())

	want := []string{
		"graph_overview", "list_facts", "node_detail", "expand_digest", "knowledge_lookup",
		"list_goals", "add_intent", "prove_goal", "goal_met", "report_planning_wait",
		"list_planning_continuations", "kill_work", "steer_work", "get_worker_output",
		"get_worker_trace", "search_all_worker_traces", "repo_map", "symbol_search",
	}
	for _, name := range want {
		if !got[name] {
			t.Errorf("CodePlannerTools missing %s", name)
		}
	}
	for _, name := range []string{
		"insert_assets", "report_finding", "add_task_scope", "list_untested_assets",
		"lease_status", "wait_for_lease", "list_assets", "list_findings",
		"add_company_scope", "record_coverage", "run_checks", "save_task_credential",
		"list_task_credentials",
	} {
		if got[name] {
			t.Errorf("CodePlannerTools must not expose %s", name)
		}
	}
	assertNoPentestOnlyTools(t, "CodePlannerTools", got)
}

// TestCodeWorkerTools pins the code worker allowlist: intent work plus the
// repository's own checks, and none of the pentest objects or planning tools.
func TestCodeWorkerTools(t *testing.T) {
	ts := NewToolSet(nil, "code_worker")
	got := toolNames(ts.CodeWorkerTools())

	want := []string{
		"get_intent_context", "record_fact", "node_detail", "list_facts",
		"get_worker_trace", "search_all_worker_traces", "task_brief",
		"run_checks", "record_verification", "repo_map", "symbol_search",
	}
	for _, name := range want {
		if !got[name] {
			t.Errorf("CodeWorkerTools missing %s", name)
		}
	}
	for _, name := range []string{
		"add_intent", "insert_assets", "report_finding", "list_assets", "list_findings",
		"lease_status", "wait_for_lease", "record_coverage", "add_task_scope",
		"save_task_credential", "list_task_credentials",
	} {
		if got[name] {
			t.Errorf("CodeWorkerTools must not expose %s", name)
		}
	}
	assertNoPentestOnlyTools(t, "CodeWorkerTools", got)
}

// TestDefaultReadOnlyTools pins the code planner's file-tool base: inspection
// only, so a planning round can never modify the checkout.
func TestDefaultReadOnlyTools(t *testing.T) {
	got := toolNames(defaultReadOnlyTools(t.TempDir()))
	for _, name := range []string{"Read", "LS", "Glob", "Grep"} {
		if !got[name] {
			t.Errorf("defaultReadOnlyTools missing %s", name)
		}
	}
	for _, name := range []string{"Write", "Edit", "MultiEdit", "Bash"} {
		if got[name] {
			t.Errorf("defaultReadOnlyTools must not expose %s", name)
		}
	}
}

// assertNoPentestOnlyTools fails on the families both code sets must omit.
func assertNoPentestOnlyTools(t *testing.T, label string, names map[string]bool) {
	t.Helper()
	for name := range names {
		if strings.HasPrefix(name, "ghidra_") {
			t.Errorf("%s must not expose %s", label, name)
		}
		if strings.Contains(name, "credential") {
			t.Errorf("%s must not expose %s", label, name)
		}
		if name == "record_coverage" || name == "lease_status" || name == "wait_for_lease" {
			t.Errorf("%s must not expose %s", label, name)
		}
	}
}

// TestToolBindingKey pins the tools-table binding mapping: code lanes share the
// base role's bindings so ToolResolve keeps their domain tools, and every other
// key is untouched.
func TestToolBindingKey(t *testing.T) {
	cases := map[string]string{
		CodePlannerKey: "planner",
		CodeWorkerKey:  "worker",
		"planner":      "planner",
		"worker":       "worker",
		"mainagent":    "mainagent",
		CodeIntakeKey:  CodeIntakeKey,
	}
	for key, want := range cases {
		if got := ToolBindingKey(key); got != want {
			t.Errorf("ToolBindingKey(%q) = %q, want %q", key, got, want)
		}
	}
	for key, want := range map[string]bool{
		CodePlannerKey: true,
		CodeWorkerKey:  true,
		"planner":      false,
		"worker":       false,
	} {
		if got := CodeAllowlistAgent(key); got != want {
			t.Errorf("CodeAllowlistAgent(%q) = %v, want %v", key, got, want)
		}
	}
	if !CodeToolBindingAllowed(CodeWorkerKey, "list_facts") {
		t.Error("code worker must keep list_facts through binding resolution")
	}
	if CodeToolBindingAllowed("worker", "list_facts") {
		t.Error("pentest worker must not gain list_facts")
	}
	if CodeToolBindingAllowed(CodeWorkerKey, "report_finding") {
		t.Error("code worker must not whitelist report_finding")
	}
}

// TestPlannerWorkerAgentKeys pins the default identity and the code overrides.
func TestPlannerWorkerAgentKeys(t *testing.T) {
	pl := NewPlanner(nil, "", t.TempDir(), nil, 0, 0)
	if got := pl.AgentKey(); got != "planner" || IsCodePlannerKey(got) {
		t.Fatalf("default planner key = %q", got)
	}
	pl.SetAgentKey(CodePlannerKey)
	if got := pl.AgentKey(); got != CodePlannerKey || !IsCodePlannerKey(got) {
		t.Fatalf("code planner key = %q", got)
	}
	pl.SetAgentKey(" ")
	if got := pl.AgentKey(); got != "planner" {
		t.Fatalf("blank planner key = %q, want planner", got)
	}

	wk := NewWorker(nil, "", t.TempDir(), nil, 0, 0)
	if got := wk.AgentKey(); got != "worker" || IsCodeWorkerKey(got) {
		t.Fatalf("default worker key = %q", got)
	}
	wk.SetAgentKey(CodeWorkerKey)
	if got := wk.AgentKey(); got != CodeWorkerKey || !IsCodeWorkerKey(got) {
		t.Fatalf("code worker key = %q", got)
	}
	wk.SetAgentKey("")
	if got := wk.AgentKey(); got != "worker" {
		t.Fatalf("blank worker key = %q, want worker", got)
	}
}

// TestCodeProofClosesGoalWithoutEvidence pins the loop contract: a code task's
// proof is its passing verification runs, so prove_goal closes the goal with
// evidence_id omitted (no fact/finding to validate or link).
func TestCodeProofClosesGoalWithoutEvidence(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	ctx := context.Background()

	repo := checksTestRepo(t, d, map[string]string{"unit": "go test ./..."})
	task := checksTestTask(t, d, repo, "cafe1234")
	if err := d.SetTaskDomain(ctx, task.ID, "code"); err != nil {
		t.Fatalf("SetTaskDomain: %v", err)
	}
	if _, err := d.UpsertSpec(ctx, db.NewSpec{
		TaskID:     task.ID,
		Problem:    "make the test pass",
		Acceptance: []db.AcceptanceCriterion{{ID: "ac-1", Text: "unit test passes"}},
	}); err != nil {
		t.Fatalf("UpsertSpec: %v", err)
	}
	if _, err := d.ApproveSpec(ctx, task.ID); err != nil {
		t.Fatalf("ApproveSpec: %v", err)
	}
	if _, err := d.CreateVerificationRun(ctx, db.NewVerificationRun{
		TaskID:      task.ID,
		CriterionID: "ac-1",
		Kind:        "unit",
		Status:      "pass",
		HeadSHA:     "cafe1234",
	}); err != nil {
		t.Fatalf("CreateVerificationRun: %v", err)
	}

	store := d.Exploration(task.ExplorationID)
	goal := addGuardNode(t, store, db.KindGoal, map[string]any{"text": "make the test pass"}, "open")
	ts := NewToolSet(store, CodePlannerKey)
	ts.SetTaskID(task.ID)
	ts.SetDB(d)

	payload, _ := json.Marshal(map[string]any{"goal_id": goal, "reason": "unit run passed"})
	res := callGuardTool(t, ts.proveGoal(), string(payload))
	if res.IsError {
		t.Fatalf("prove_goal without evidence_id: %s", res.Flatten())
	}
	if got := nodeState(t, store, goal); got != "met" {
		t.Fatalf("goal state = %q, want met", got)
	}
	if !ts.GoalMet {
		t.Fatalf("GoalMet = false; every goal is met and the task should complete")
	}
}
