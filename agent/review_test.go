package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arbaz-wft/anvil/db"
)

// reviewTestGit runs one git command in dir with a fixed identity, failing the
// test on error.
func reviewTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=anvil-test", "GIT_AUTHOR_EMAIL=anvil-test@example.test",
		"GIT_COMMITTER_NAME=anvil-test", "GIT_COMMITTER_EMAIL=anvil-test@example.test",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestDiffStatSizesTrackedAndUntrackedChanges pins the gate's input: files and
// added+deleted lines include untracked files, the SHA is content-derived and
// stable, and the patch names the new files the diff itself cannot show.
func TestDiffStatSizesTrackedAndUntrackedChanges(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	dir := t.TempDir()
	reviewTestGit(t, dir, "init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reviewTestGit(t, dir, "add", "-A")
	reviewTestGit(t, dir, "-c", "user.name=anvil-test", "-c", "user.email=anvil-test@example.test", "commit", "-qm", "base")
	base := reviewTestGit(t, dir, "rev-parse", "HEAD")

	// one tracked modification (+2/-1) and two untracked files (3 and 2 lines).
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("one\nTWO\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("alpha\nbeta\ngamma\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tail.txt"), []byte("x\ny"), 0o644); err != nil {
		t.Fatal(err)
	}
	files, lines, diffSHA, patch, err := DiffStat(ctx, dir, base)
	if err != nil {
		t.Fatalf("DiffStat: %v", err)
	}
	if files != 3 {
		t.Fatalf("files = %d, want 3 (1 tracked + 2 untracked)", files)
	}
	if lines != 8 {
		t.Fatalf("lines = %d, want 8 (3 tracked + 3 + 2 untracked)", lines)
	}
	if len(diffSHA) != 64 || strings.Trim(diffSHA, "0123456789abcdef") != "" {
		t.Fatalf("diffSHA = %q, want 64 lowercase hex chars", diffSHA)
	}
	for _, want := range []string{"+TWO", "+three", "Untracked files", "new.txt", "tail.txt"} {
		if !strings.Contains(patch, want) {
			t.Errorf("patch missing %q:\n%s", want, patch)
		}
	}

	// The same worktree must hash identically: the reviewer cache keys on it.
	_, _, again, _, err := DiffStat(ctx, dir, base)
	if err != nil {
		t.Fatalf("DiffStat (repeat): %v", err)
	}
	if again != diffSHA {
		t.Fatalf("diffSHA is not stable: %q then %q", diffSHA, again)
	}

	// A changed file changes the key.
	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("alpha\nbeta\ngamma\ndelta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, changed, _, err := DiffStat(ctx, dir, base)
	if err != nil {
		t.Fatalf("DiffStat (changed): %v", err)
	}
	if changed == diffSHA {
		t.Fatal("diffSHA did not change when the worktree changed")
	}
}

func TestDiffStatRejectsMissingPath(t *testing.T) {
	if _, _, _, _, err := DiffStat(context.Background(), "   ", "abc"); err == nil {
		t.Fatal("DiffStat accepted an empty checkout path")
	}
}

func TestParseVerdict(t *testing.T) {
	cases := []struct {
		name       string
		reply      string
		pass       bool
		wantReason string
	}{
		{name: "pass", reply: "VERDICT: PASS\nlooks minimal and in scope", pass: true, wantReason: "looks minimal and in scope"},
		{name: "fail", reply: "VERDICT: FAIL\nunrelated file changed", pass: false, wantReason: "unrelated file changed"},
		{name: "lowercase", reply: "verdict: pass", pass: true, wantReason: ""},
		{name: "mixed case", reply: "Verdict: Fail — leaked API key in config", pass: false, wantReason: "leaked API key in config"},
		{name: "not first line", reply: "I read the diff.\n\nVERDICT: PASS\nAll criteria are covered.", pass: true, wantReason: "All criteria are covered."},
		{name: "first verdict wins", reply: "VERDICT: PASS\nVERDICT: FAIL", pass: true, wantReason: "VERDICT: FAIL"},
		{name: "missing verdict is a failure", reply: "This looks fine to me, ship it.", pass: false, wantReason: "This looks fine to me, ship it."},
		{name: "empty reply", reply: "   \n", pass: false, wantReason: "empty reply"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pass, reason := ParseVerdict(tc.reply)
			if pass != tc.pass {
				t.Fatalf("pass = %v, want %v (reason %q)", pass, tc.pass, reason)
			}
			if !strings.Contains(reason, tc.wantReason) {
				t.Fatalf("reason = %q, want it to contain %q", reason, tc.wantReason)
			}
		})
	}
}

// reviewerRun builds one reviewer verification row for the cache/pass tests.
func reviewerRun(id int64, status, head, diffSHA string, required bool) db.VerificationRun {
	summary, _ := json.Marshal(map[string]any{
		"required": required,
		"diff_sha": diffSHA,
		"note":     "review",
	})
	return db.VerificationRun{ID: id, Kind: "manual", Target: "reviewer", Status: status, HeadSHA: head, Summary: summary}
}

func TestReviewCached(t *testing.T) {
	runs := []db.VerificationRun{
		{ID: 1, Kind: "unit", Status: "pass"},
		reviewerRun(2, "fail", "abc", "sha-1", true),
	}
	cases := []struct {
		name    string
		runs    []db.VerificationRun
		diffSHA string
		want    bool
	}{
		{name: "same diff cached", runs: runs, diffSHA: "sha-1", want: true},
		{name: "different diff not cached", runs: runs, diffSHA: "sha-2", want: false},
		{name: "empty diff not cached", runs: runs, diffSHA: "", want: false},
		{name: "no reviewer rows", runs: []db.VerificationRun{{ID: 1, Kind: "unit"}}, diffSHA: "sha-1", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ReviewCached(tc.runs, tc.diffSHA); got != tc.want {
				t.Fatalf("ReviewCached = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReviewerPassed(t *testing.T) {
	cases := []struct {
		name    string
		runs    []db.VerificationRun
		head    string
		diffSHA string
		want    bool
	}{
		{name: "no reviewer run", runs: nil, head: "abc", diffSHA: "sha-1", want: false},
		{name: "pass at the same head and diff", runs: []db.VerificationRun{reviewerRun(1, "pass", "abc", "sha-1", true)}, head: "abc", diffSHA: "sha-1", want: true},
		{name: "fail is not a pass", runs: []db.VerificationRun{reviewerRun(1, "fail", "abc", "sha-1", true)}, head: "abc", diffSHA: "sha-1", want: false},
		{name: "pass at another head", runs: []db.VerificationRun{reviewerRun(1, "pass", "old", "sha-1", true)}, head: "abc", diffSHA: "sha-1", want: false},
		{name: "pass for another diff", runs: []db.VerificationRun{reviewerRun(1, "pass", "abc", "sha-2", true)}, head: "abc", diffSHA: "sha-1", want: false},
		{
			name:    "later fail supersedes a pass",
			runs:    []db.VerificationRun{reviewerRun(1, "pass", "abc", "sha-1", true), reviewerRun(2, "fail", "abc", "sha-1", true)},
			head:    "abc",
			diffSHA: "sha-1",
			want:    false,
		},
		{
			name:    "below-threshold attestation is not a review",
			runs:    []db.VerificationRun{reviewerRun(1, "pass", "abc", "sha-1", false)},
			head:    "abc",
			diffSHA: "sha-1",
			want:    false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := reviewerPassed(tc.runs, tc.head, tc.diffSHA); got != tc.want {
				t.Fatalf("reviewerPassed = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestProveCodeGoalReviewerFailsClosed pins the fail-closed contract: when the
// wired reviewer errors, prove_goal refuses and leaves the goal open instead of
// silently skipping the gate.
func TestProveCodeGoalReviewerFailsClosed(t *testing.T) {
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
	// Threshold 0 keeps DiffStat out of the test (the checkout path is virtual);
	// the callback is still set so its error must fail closed.
	ts.SetReviewThreshold(0)
	ts.SetReviewChange(func(context.Context, int64) error {
		return context.DeadlineExceeded
	})

	payload, _ := json.Marshal(map[string]any{"goal_id": goal, "reason": "unit run passed"})
	res := callGuardTool(t, ts.proveGoal(), string(payload))
	if !res.IsError || !strings.Contains(res.Flatten(), "reviewer could not run") {
		t.Fatalf("prove_goal with a failing reviewer = IsError=%v %q, want a fail-closed refusal", res.IsError, res.Flatten())
	}
	if got := nodeState(t, store, goal); got != "open" {
		t.Fatalf("goal state = %q, want open", got)
	}
}
