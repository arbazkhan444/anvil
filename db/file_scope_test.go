package db

import (
	"context"
	"testing"
)

// TestFileScopesInFlight reads payload.file_scope from the intents of one task
// that are still open or running; finished intents and intents without a scope
// are excluded. Skips without PostgreSQL.
func TestFileScopesInFlight(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	defer d.Close()
	ctx := context.Background()

	expID, err := d.CreateExploration("file-scope-test", "test")
	if err != nil {
		t.Fatalf("create exploration: %v", err)
	}
	defer d.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	es := d.Exploration(expID)

	if _, err := es.AddIntent(map[string]any{"summary": "open work", "file_scope": []string{"svc/a"}}, 5, nil, "planner"); err != nil {
		t.Fatalf("add open intent: %v", err)
	}
	runningID, err := es.AddIntent(map[string]any{"summary": "running work", "file_scope": []string{"svc/b/*.go", "svc/b/cmd"}}, 5, nil, "planner")
	if err != nil {
		t.Fatalf("add running intent: %v", err)
	}
	if ok, err := es.ClaimIntent(runningID, "worker"); err != nil || !ok {
		t.Fatalf("claim running intent: ok=%v err=%v", ok, err)
	}
	doneID, err := es.AddIntent(map[string]any{"summary": "done work", "file_scope": []string{"svc/c"}}, 5, nil, "planner")
	if err != nil {
		t.Fatalf("add done intent: %v", err)
	}
	if err := es.SetIntentState(doneID, "done"); err != nil {
		t.Fatalf("settle done intent: %v", err)
	}
	if _, err := es.AddIntent(map[string]any{"summary": "scope-less work"}, 5, nil, "planner"); err != nil {
		t.Fatalf("add scope-less intent: %v", err)
	}

	want := map[string]bool{"svc/a": true, "svc/b/*.go": true, "svc/b/cmd": true}
	scopes, err := es.FileScopesInFlight(ctx)
	if err != nil {
		t.Fatalf("FileScopesInFlight: %v", err)
	}
	if len(scopes) != len(want) {
		t.Fatalf("in-flight scopes = %v, want %d entries", scopes, len(want))
	}
	for _, s := range scopes {
		if !want[s] {
			t.Fatalf("unexpected in-flight scope %q (all: %v)", s, scopes)
		}
	}

	// The explicit-exploration variant reads the same rows.
	direct, err := d.FileScopesInFlight(ctx, expID)
	if err != nil {
		t.Fatalf("DB.FileScopesInFlight: %v", err)
	}
	if len(direct) != len(scopes) {
		t.Fatalf("DB.FileScopesInFlight = %v, store = %v", direct, scopes)
	}
}
