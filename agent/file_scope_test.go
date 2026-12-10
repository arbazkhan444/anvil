package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/arbaz-wft/anvil/db"
)

func TestFileScopeOverlap(t *testing.T) {
	cases := []struct {
		name     string
		a, b     string
		overlaps bool
	}{
		{"equal", "svc/a", "svc/a", true},
		{"prefix path", "svc/a", "svc/a/b.go", true},
		{"prefix path reverse", "svc/a/b.go", "svc/a", true},
		{"same component not prefix", "svc/ab", "svc/a", false},
		{"sibling disjoint", "svc/a", "svc/b", false},
		{"wildcard dir", "svc/a/*.go", "svc/a/b.go", true},
		{"wildcard whole tree", "svc/a*", "svc/ab/c.go", false},
		{"glob matches everything", "*", "svc/a", true},
		{"empty left", "", "svc/a", false},
		{"empty right", "svc/a", "", false},
		{"both empty", "", "", false},
		{"whitespace only", "  ", "svc/a", false},
		{"trailing slash", "svc/a/", "svc/a/b", true},
		{"character class", "svc/[ab]/x", "svc/a/x/y.go", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := fileScopeOverlap(c.a, c.b); got != c.overlaps {
				t.Fatalf("fileScopeOverlap(%q,%q) = %v, want %v", c.a, c.b, got, c.overlaps)
			}
			if got := fileScopeOverlap(c.b, c.a); got != c.overlaps {
				t.Fatalf("fileScopeOverlap(%q,%q) = %v, want %v (symmetric)", c.b, c.a, got, c.overlaps)
			}
		})
	}
}

func TestConflictingFileScopeNamesFirstPair(t *testing.T) {
	scope, existing, ok := conflictingFileScope([]string{"svc/web", "svc/api/handler.go"}, []string{"svc/other", "svc/api"})
	if !ok || scope != "svc/api/handler.go" || existing != "svc/api" {
		t.Fatalf("conflict = (%q,%q,%v), want (svc/api/handler.go,svc/api,true)", scope, existing, ok)
	}
	if _, _, ok := conflictingFileScope([]string{"svc/web"}, []string{"svc/api"}); ok {
		t.Fatal("disjoint scopes reported a conflict")
	}
	if _, _, ok := conflictingFileScope(nil, []string{"svc/api"}); ok {
		t.Fatal("empty new scope reported a conflict")
	}
	if err := (&ToolSet{}).checkFileScopeConflict([]string{"svc/a"}); err != nil {
		t.Fatalf("nil store check = %v, want nil", err)
	}
}

func TestNormalizeFileScopesAndCriterionIDs(t *testing.T) {
	got := normalizeFileScopes([]string{" svc/a ", "", "  ", "svc/b"})
	if len(got) != 2 || got[0] != "svc/a" || got[1] != "svc/b" {
		t.Fatalf("normalizeFileScopes = %v", got)
	}
	if normalizeFileScopes(nil) != nil {
		t.Fatal("normalizeFileScopes(nil) should be nil")
	}
	ids, err := normalizeCriterionIDs([]string{" ac-1 ", "ac-2"})
	if err != nil || len(ids) != 2 || ids[0] != "ac-1" {
		t.Fatalf("normalizeCriterionIDs = %v, %v", ids, err)
	}
	if _, err := normalizeCriterionIDs([]string{"ac-1", "   "}); err == nil {
		t.Fatal("normalizeCriterionIDs accepted an empty id")
	}
}

// TestAddIntentFileScopeAndCriteria drives the real tool: a code-relevant
// intent stores file_scope/criterion_ids, an overlapping scope is refused, and
// a disjoint one is accepted. Uses the PG-backed store (skips without a DB).
func TestAddIntentFileScopeAndCriteria(t *testing.T) {
	d := testDB(t)
	defer d.Close()

	expID, err := d.CreateExploration("add-intent-file-scope", "test")
	if err != nil {
		t.Fatalf("create exploration: %v", err)
	}
	defer d.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	es := d.Exploration(expID)
	ts := NewToolSet(es, "planner")
	tool := ts.addIntent()

	call := func(payload map[string]any) string {
		t.Helper()
		raw, _ := json.Marshal(payload)
		res, err := tool.Call(context.Background(), raw, nil)
		if err != nil {
			t.Fatalf("addIntent Call error: %v", err)
		}
		return res.Flatten()
	}

	out := call(map[string]any{
		"summary":       "implement handler",
		"file_scope":    []string{"svc/api/handler.go"},
		"criterion_ids": []string{"ac-1", "ac-2"},
	})
	if !strings.Contains(out, "intent created") {
		t.Fatalf("first intent = %q", out)
	}
	intents, err := es.ListByKind(db.KindIntent, 10)
	if err != nil || len(intents) != 1 {
		t.Fatalf("intents = %d, %v", len(intents), err)
	}
	var payload map[string]any
	if err := json.Unmarshal(intents[0].Payload, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	scope, _ := payload["file_scope"].([]any)
	if len(scope) != 1 || scope[0] != "svc/api/handler.go" {
		t.Fatalf("payload file_scope = %v", payload["file_scope"])
	}
	crit, _ := payload["criterion_ids"].([]any)
	if len(crit) != 2 || crit[0] != "ac-1" {
		t.Fatalf("payload criterion_ids = %v", payload["criterion_ids"])
	}

	// Overlaps svc/api/handler.go through its shared parent.
	out = call(map[string]any{"summary": "edit handler too", "file_scope": []string{"svc/api"}})
	if !strings.Contains(out, "overlaps") || !strings.Contains(out, "svc/api/handler.go") {
		t.Fatalf("overlapping intent = %q, want an overlap refusal naming the conflict", out)
	}

	// A blank criterion id is refused before anything is created.
	out = call(map[string]any{"summary": "bad criteria", "criterion_ids": []string{" "}})
	if !strings.Contains(out, "criterion_ids") {
		t.Fatalf("blank criterion id = %q", out)
	}

	// Disjoint scope is accepted, and pentest-style intents without a scope stay
	// untouched.
	if out = call(map[string]any{"summary": "implement web", "file_scope": []string{"svc/web"}}); !strings.Contains(out, "intent created") {
		t.Fatalf("disjoint intent = %q", out)
	}
	if out = call(map[string]any{"summary": "no scope"}); !strings.Contains(out, "intent created") {
		t.Fatalf("scope-less intent = %q", out)
	}
}

// TestAddIntentFileScopeDomainGate pins the domain gate: a known pentest task
// keeps its old behavior even when a scope is supplied, while a code task
// refuses an overlapping scope. Uses the PG-backed store (skips without a DB).
func TestAddIntentFileScopeDomainGate(t *testing.T) {
	d := testDB(t)
	defer d.Close()
	ctx := context.Background()

	expID, err := d.CreateExploration("add-intent-domain-gate", "test")
	if err != nil {
		t.Fatalf("create exploration: %v", err)
	}
	defer d.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	var taskID int64
	if err := d.QueryRowContext(ctx, `INSERT INTO tasks(description, goal, exploration_id, status, paused)
VALUES ('domain gate', 'test', $1, 'paused', true) RETURNING id`, expID).Scan(&taskID); err != nil {
		t.Fatalf("create task: %v", err)
	}
	defer d.Exec(`DELETE FROM tasks WHERE id=$1`, taskID)

	es := d.Exploration(expID)
	ts := NewToolSet(es, "planner")
	ts.SetDB(d)
	ts.SetTaskID(taskID)
	tool := ts.addIntent()
	call := func(payload map[string]any) string {
		t.Helper()
		raw, _ := json.Marshal(payload)
		res, err := tool.Call(ctx, raw, nil)
		if err != nil {
			t.Fatalf("addIntent Call error: %v", err)
		}
		return res.Flatten()
	}

	// Pentest (the default): overlapping scopes are not a conflict.
	if out := call(map[string]any{"summary": "pentest one", "file_scope": []string{"svc/app"}}); !strings.Contains(out, "intent created") {
		t.Fatalf("pentest first intent = %q", out)
	}
	if out := call(map[string]any{"summary": "pentest two", "file_scope": []string{"svc/app/main.go"}}); !strings.Contains(out, "intent created") {
		t.Fatalf("pentest overlapping intent = %q, want it accepted", out)
	}

	// Code: the same overlap is refused.
	if err := d.SetTaskDomain(ctx, taskID, "code"); err != nil {
		t.Fatalf("set code domain: %v", err)
	}
	if out := call(map[string]any{"summary": "code three", "file_scope": []string{"svc/app/other.go"}}); !strings.Contains(out, "overlaps") {
		t.Fatalf("code overlapping intent = %q, want an overlap refusal", out)
	}
}
